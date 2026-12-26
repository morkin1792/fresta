package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-yamux/v5"
	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	"google.golang.org/protobuf/proto"
)

// The message link is the fallback for networks where calls do not work. It
// carries a byte stream in WhatsApp "peer" messages, which go from one linked
// device straight to another device of the same account (the phone never sees
// them). With files enabled, large backlogs travel as encrypted blobs on
// WhatsApp's media servers and only a pointer goes in the message.
//
// A frame is a document message whose file name is "wp2:<session>:<seq>:<ack>"
// and whose thumbnail field holds the bytes (or whose media fields point at a
// blob). ack is the next sequence number the sender of the frame expects, with a
// "!" suffix when it is stuck waiting for exactly that frame. seq may instead be
// "ack" (no data), "hello" (client looking for the server), "ready" (the
// server's answer) or "close".
//
// WhatsApp occasionally fails to decrypt a message when both ends send at once,
// so frames are acknowledged and resent until they arrive.
const (
	msgTag       = "wp2"
	msgInlineMax = 48 << 10  // bytes in one message
	msgWindow    = 512 << 10 // unacknowledged bytes before sending pauses (text)
	blobMin      = 128 << 10 // backlog that makes a media blob worthwhile
	blobFirst    = 512 << 10 // size of a blob before the upload speed is known
	blobMax      = 1 << 20   // largest blob: larger ones time out on a slow line, several at once
	blobWindow   = 4 << 20   // unacknowledged bytes before sending pauses (files)
	blobUploads  = 3         // blobs uploading at once
	msgHeldMax   = 512       // out-of-order frames kept while waiting for a gap
)

// Timers (variables so tests can shorten them).
var (
	msgCoalesce = 120 * time.Millisecond // how long a small write waits to be merged with others
	msgAckDelay = 300 * time.Millisecond // how long an ack may wait for a data frame to ride on
	msgGapWait  = 2 * time.Second        // how long a gap may last before asking for a resend
	msgResend   = 10 * time.Second       // unacknowledged frames are resent after this
)

// helloFresh is far more than a client waits, for a server whose clock is a little off.
const helloFresh = 3 * time.Minute

// sentFrame is a frame kept until the other end acknowledges it.
type sentFrame struct {
	doc  *waE2E.DocumentMessage // nil while its blob is still uploading
	size int
	sent time.Time // zero until first sent
}

// msgConn is one end of a message link: a reliable, ordered byte stream.
type msgConn struct {
	s     *Session
	sid   string
	files bool
	peer  types.JID // the other end's device
	// send transmits one frame; field is "<seq>:<ack>".
	send func(ctx context.Context, field string, doc *waE2E.DocumentMessage) error

	mu       sync.Mutex
	cond     *sync.Cond
	err      error
	out      []byte                // bytes not yet cut into frames
	outSince time.Time             // when out last went from empty to non-empty
	sendSeq  uint64                // next sequence number to assign
	unacked  map[uint64]*sentFrame // frames the peer has not acknowledged
	pending  int                   // bytes in unacked
	uploads  int                   // blobs uploading
	upRate   float64               // recent blob upload speed, bytes per second
	resend   uint64                // frame the peer says it is missing (valid if want)
	want     bool

	in     []byte            // received bytes ready for Read
	next   uint64            // next sequence number expected
	held   map[uint64][]byte // frames received ahead of next
	coming map[uint64]bool   // frames whose blob is downloading
	gapAt  time.Time         // when the current gap was first seen, or last reported
	ackDue time.Time         // when an ack became owed (zero: none owed)
}

func (s *Session) newMsgConn(sid string, peer types.JID, files bool) *msgConn {
	c := &msgConn{s: s, sid: sid, peer: peer, files: files}
	c.send = func(ctx context.Context, field string, doc *waE2E.DocumentMessage) error {
		return s.sendFrame(ctx, c.peerJID(), sid, field, doc)
	}
	c.start()
	s.msgMu.Lock()
	s.msgConns[sid] = c
	s.msgMu.Unlock()
	return c
}

// start runs the link's sender and timers.
func (c *msgConn) start() {
	c.unacked, c.held, c.coming = map[uint64]*sentFrame{}, map[uint64][]byte{}, map[uint64]bool{}
	c.cond = sync.NewCond(&c.mu)
	go c.sendLoop()
	go func() { // timers: wake the send loop so it can ack and resend
		t := time.NewTicker(msgCoalesce / 2)
		defer t.Stop()
		for range t.C {
			c.mu.Lock()
			for c.err == nil && len(c.out) == 0 && len(c.unacked) == 0 && len(c.held) == 0 && c.ackDue.IsZero() {
				c.cond.Wait() // nothing to time: let the processor sleep
			}
			dead := c.err != nil
			c.cond.Broadcast()
			c.mu.Unlock()
			if dead {
				return
			}
		}
	}()
}

func (c *msgConn) window() int {
	if c.files {
		return blobWindow
	}
	return msgWindow
}

func (c *msgConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.out)+c.pending >= c.window() && c.err == nil {
		c.cond.Wait()
	}
	if c.err != nil {
		return 0, c.err
	}
	if len(c.out) == 0 {
		c.outSince = time.Now()
	}
	c.out = append(c.out, p...)
	c.cond.Broadcast()
	return len(p), nil
}

func (c *msgConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.in) == 0 && c.err == nil {
		c.cond.Wait()
	}
	if len(c.in) == 0 {
		return 0, c.err
	}
	n := copy(p, c.in)
	c.in = c.in[n:]
	return n, nil
}

func (c *msgConn) Close() error {
	if peer := c.peerJID(); c.fail(net.ErrClosed) && !peer.IsEmpty() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.s.sendFrame(ctx, peer, c.sid, "close", &waE2E.DocumentMessage{})
	}
	return nil
}

// The rest of net.Conn, which yamux asks for; deadlines are not needed, since a
// dead link is noticed by yamux's keepalive, which closes it.
func (*msgConn) LocalAddr() net.Addr              { return linkAddr{} }
func (*msgConn) RemoteAddr() net.Addr             { return linkAddr{} }
func (*msgConn) SetDeadline(time.Time) error      { return nil }
func (*msgConn) SetReadDeadline(time.Time) error  { return nil }
func (*msgConn) SetWriteDeadline(time.Time) error { return nil }

func (c *msgConn) peerJID() types.JID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peer
}

// fail ends the link with err; it reports whether this call was the one to do so.
func (c *msgConn) fail(err error) bool {
	c.mu.Lock()
	first := c.err == nil
	if first {
		c.err = err
		c.cond.Broadcast()
	}
	c.mu.Unlock()
	if first && c.s != nil {
		c.s.msgMu.Lock()
		delete(c.s.msgConns, c.sid)
		c.s.msgMu.Unlock()
	}
	return first
}

// gapStuck reports whether the reader has waited long enough for a missing
// frame to ask for it again. Call with mu held.
func (c *msgConn) gapStuck(now time.Time) bool {
	return len(c.held) > 0 && !c.coming[c.next] && now.Sub(c.gapAt) > msgGapWait
}

// ackField is the acknowledgement carried by every outgoing frame. Call with mu held.
func (c *msgConn) ackField(now time.Time) string {
	c.ackDue = time.Time{}
	a := strconv.FormatUint(c.next, 10)
	if c.gapStuck(now) {
		c.gapAt = now // ask again only after another wait
		a += "!"
	}
	return a
}

// nextFrame picks the most urgent thing to send: a resend, then new data, then
// a bare acknowledgement. It returns seq "" when there is nothing to send yet.
// Call with mu held.
func (c *msgConn) nextFrame(now time.Time) (seq string, doc *waE2E.DocumentMessage) {
	for {
		n, f := c.dueResend(now)
		if f == nil {
			n, f = c.nextUnsent()
		}
		if f != nil {
			f.sent = now
			return strconv.FormatUint(n, 10), proto.Clone(f.doc).(*waE2E.DocumentMessage)
		}
		if !c.cut() {
			break
		}
	}
	if (!c.ackDue.IsZero() && now.Sub(c.ackDue) >= msgAckDelay) || c.gapStuck(now) {
		return "ack", &waE2E.DocumentMessage{}
	}
	return "", nil
}

// sendLoop is the only sender.
func (c *msgConn) sendLoop() {
	for {
		c.mu.Lock()
		seq, doc := c.nextFrame(time.Now())
		for seq == "" && c.err == nil {
			c.cond.Wait()
			seq, doc = c.nextFrame(time.Now())
		}
		if c.err != nil {
			c.mu.Unlock()
			return
		}
		ack := c.ackField(time.Now())
		c.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		err := c.send(ctx, seq+":"+ack, doc)
		cancel()
		if n, e := strconv.ParseUint(seq, 10, 64); e == nil {
			c.mu.Lock()
			if f := c.unacked[n]; f != nil {
				f.sent = time.Now() // sending it can take longer than the wait for its ack
			}
			c.mu.Unlock()
		}
		if err != nil {
			// The frame stays in unacked and is resent. Only a dead connection to
			// WhatsApp makes this repeat, and then yamux's keepalive gives up.
			time.Sleep(time.Second)
		}
	}
}

// dueResend returns a sent frame that should go again: the one the peer asked
// for, or one unacknowledged for too long. Call with mu held.
func (c *msgConn) dueResend(now time.Time) (uint64, *sentFrame) {
	if c.want {
		c.want = false
		if f := c.unacked[c.resend]; f != nil && !f.sent.IsZero() && now.Sub(f.sent) > msgGapWait {
			return c.resend, f
		}
	}
	for n, f := range c.unacked {
		if !f.sent.IsZero() && now.Sub(f.sent) > msgResend {
			return n, f
		}
	}
	return 0, nil
}

// nextUnsent returns the lowest-numbered frame that is ready but never sent.
// Call with mu held.
func (c *msgConn) nextUnsent() (uint64, *sentFrame) {
	var best uint64
	var bf *sentFrame
	for n, f := range c.unacked {
		if f.doc != nil && f.sent.IsZero() && (bf == nil || n < best) {
			best, bf = n, f
		}
	}
	return best, bf
}

// cut moves queued bytes into a new frame, if the window has room. Large
// backlogs become blobs (uploaded in the background); while a blob uploads,
// later bytes wait rather than overtake it. Call with mu held.
func (c *msgConn) cut() bool {
	if len(c.out) == 0 || c.pending >= c.window() {
		return false
	}
	blob := c.files && len(c.out) >= blobMin
	if (blob && c.uploads >= blobUploads) || (!blob && c.uploads > 0) {
		return false
	}
	// Small writes wait a moment for company: fewer, fuller messages are faster
	// overall and draw less attention than a stream of tiny ones.
	if len(c.out) < msgInlineMax && time.Since(c.outSince) < msgCoalesce {
		return false
	}
	n := min(len(c.out), msgInlineMax)
	if len(c.out) >= 4*msgInlineMax {
		n = 3 * msgInlineMax // a deep backlog: fewer, larger messages carry more
	}
	if blob {
		// Sized to take about two seconds to upload: small on a slow line, so
		// nothing waits long behind a blob; large on a fast one, for throughput.
		size := blobFirst
		if c.upRate > 0 {
			size = min(max(int(c.upRate*2), blobMin), blobMax)
		}
		n = min(len(c.out), size)
	}
	chunk := c.out[:n:n]
	c.out = c.out[n:]
	f := &sentFrame{size: n}
	c.unacked[c.sendSeq] = f
	c.sendSeq++
	c.pending += n
	if !blob {
		f.doc = &waE2E.DocumentMessage{JPEGThumbnail: chunk}
		return true
	}
	c.uploads++
	go func() {
		var up whatsmeow.UploadResponse
		var err error
		var start time.Time
		for try := range 3 { // one hiccup must not cost the whole link
			if try > 0 {
				time.Sleep(2 * time.Second)
			}
			c.mu.Lock()
			dead := c.err != nil
			c.mu.Unlock()
			if dead {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			start = time.Now()
			up, err = c.s.wa.Upload(ctx, chunk, whatsmeow.MediaDocument)
			cancel()
			if err == nil {
				break
			}
		}
		if err != nil {
			c.fail(fmt.Errorf("upload blob: %w", err))
			return
		}
		c.mu.Lock()
		// Uploads share the line, so one blob's rate times those in flight
		// approximates what the line carries.
		c.upRate = float64(len(chunk)) / time.Since(start).Seconds() * float64(c.uploads)
		f.doc = &waE2E.DocumentMessage{
			URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: proto.Uint64(up.FileLength),
			Mimetype: proto.String("application/octet-stream"),
		}
		c.uploads--
		c.cond.Broadcast()
		c.mu.Unlock()
	}()
	return true
}

// acked drops frames the peer has confirmed, and notes a resend request.
func (c *msgConn) acked(field string) {
	stuck := strings.HasSuffix(field, "!")
	upTo, err := strconv.ParseUint(strings.TrimSuffix(field, "!"), 10, 64)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for n, f := range c.unacked {
		if n < upTo {
			c.pending -= f.size
			delete(c.unacked, n)
		}
	}
	if stuck {
		c.resend, c.want = upTo, true
	}
	c.cond.Broadcast()
}

// deliver hands a received frame's bytes to the reader, in sequence order.
func (c *msgConn) deliver(seq uint64, data []byte) {
	if c.store(seq, data) {
		c.fail(errors.New("message link lost a frame for good"))
	}
}

// store records a frame and reports whether the reorder buffer overflowed.
func (c *msgConn) store(seq uint64, data []byte) (overflow bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ackDue.IsZero() {
		c.ackDue = time.Now() // even a duplicate is acknowledged: its ack may have been lost
		c.cond.Broadcast()
	}
	if _, dup := c.held[seq]; dup || seq < c.next || c.err != nil {
		return false
	}
	if len(c.held) == 0 {
		c.gapAt = time.Now()
	}
	c.held[seq] = data
	for {
		d, ok := c.held[c.next]
		if !ok {
			break
		}
		delete(c.held, c.next)
		c.in = append(c.in, d...)
		c.next++
	}
	c.cond.Broadcast()
	return len(c.held) > msgHeldMax
}

// sendFrame sends one frame to a device of this account.
func (s *Session) sendFrame(ctx context.Context, to types.JID, sid, seq string, doc *waE2E.DocumentMessage) error {
	doc.FileName = proto.String(msgTag + ":" + sid + ":" + seq)
	_, err := s.wa.SendMessage(ctx, to, &waE2E.Message{DocumentMessage: doc}, whatsmeow.SendRequestExtra{Peer: true})
	return err
}

// onMessage routes incoming frames. Only frames from this account's own devices
// are accepted: the message link exists in one-number mode only.
func (s *Session) onMessage(evt any) {
	m, ok := evt.(*events.Message)
	if !ok {
		return
	}
	if m.Info.Category != "peer" {
		s.onChat(m)
		return
	}
	if !s.ownAccount(m.Info.Sender) { // by LID or by number, whichever WhatsApp used
		return
	}
	doc := m.Message.GetDocumentMessage()
	parts := strings.Split(doc.GetFileName(), ":")
	if len(parts) < 3 || parts[0] != msgTag {
		return
	}
	sid, seq := parts[1], parts[2]
	s.msgMu.Lock()
	c := s.msgConns[sid]
	accept := s.msgAccept
	s.msgMu.Unlock()

	switch seq {
	case "hello": // a client is looking for the server
		// One that WhatsApp kept while the server was away is from a client that no longer waits.
		if c == nil && accept != nil && time.Since(m.Info.Timestamp) < helloFresh {
			c = s.newMsgConn(sid, m.Info.Sender, doc.GetMimetype() == "files")
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				if err := s.sendFrame(ctx, m.Info.Sender, sid, "ready", &waE2E.DocumentMessage{}); err != nil {
					c.fail(err)
					return
				}
				accept(c)
			}()
		}
		return
	case "ready": // the server answered our hello
		if c != nil {
			c.mu.Lock()
			if c.peer.IsEmpty() {
				c.peer = m.Info.Sender
				c.cond.Broadcast()
			}
			c.mu.Unlock()
		}
		return
	case "close":
		if c != nil && c.peerJID() == m.Info.Sender {
			c.fail(net.ErrClosed)
		}
		return
	}
	if c == nil || c.peerJID() != m.Info.Sender || len(parts) != 4 {
		return
	}
	c.onFrame(seq, parts[3], doc)
}

// onFrame handles a received data or ack frame.
func (c *msgConn) onFrame(seq, ack string, doc *waE2E.DocumentMessage) {
	c.acked(ack)
	n, err := strconv.ParseUint(seq, 10, 64)
	if err != nil {
		return // a bare "ack"
	}
	if doc.GetDirectPath() == "" {
		c.deliver(n, doc.GetJPEGThumbnail())
		return
	}
	// The pointer is resent until the blob has arrived, which can take longer
	// than the sender waits: it must not be downloaded several times over.
	c.mu.Lock()
	_, held := c.held[n]
	again := held || n < c.next || c.coming[n]
	if !again {
		c.coming[n] = true
	}
	if again && c.ackDue.IsZero() {
		c.ackDue = time.Now()
		c.cond.Broadcast()
	}
	c.mu.Unlock()
	if again {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		data, err := c.s.wa.Download(ctx, doc)
		c.mu.Lock()
		delete(c.coming, n)
		c.mu.Unlock()
		if err != nil {
			return // treated as a lost frame: the pointer is resent and tried again
		}
		c.deliver(n, data)
	}()
}

// dialMsg opens a message link to the server: it says hello to every other
// linked device of the account and uses the one that answers.
func (s *Session) dialMsg(ctx context.Context, files bool) (mux, error) {
	c, err := s.hello(ctx, files)
	if err != nil {
		return nil, err
	}
	y, err := yamux.Client(c, msgYamuxConf(files), nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	return yamuxMux{y: y}, nil
}

// findServer returns the device number of the server linked to this account.
// It asks over messages, which go to the account's linked devices and never to
// its phone, and works with a server of any version.
func (s *Session) findServer(ctx context.Context) (uint16, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, err := s.hello(ctx, false)
	if err != nil {
		return 0, err
	}
	device := c.peerJID().Device
	// ponytail: this opens a message link only to close it, which the server
	// logs as a client coming and going; a "who is the server" frame would be
	// cleaner once no older server is left to answer it.
	c.Close()
	return device, nil
}

// NoneLinked is the reason when no other device of the number can be the server.
const NoneLinked = "there is no other linked device to reach; is it linked to this number?"

// hello asks this account's other linked devices for the server and returns the
// message link to the one that answers.
func (s *Session) hello(ctx context.Context, files bool) (*msgConn, error) {
	self := s.wa.Store.GetLID()
	devices, err := s.wa.GetUserDevices(ctx, []types.JID{self.ToNonAD()})
	if err != nil {
		return nil, fmt.Errorf("list linked devices: %w", err)
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	sid := hex.EncodeToString(b[:])

	// The link exists before its peer is known, so "ready" finds it; its sender
	// has nothing to send until the first Write, which comes after.
	c := s.newMsgConn(sid, types.EmptyJID, files)
	hello := &waE2E.DocumentMessage{}
	if files {
		hello.Mimetype = proto.String("files")
	}
	asked := 0
	var failed error
	for _, d := range devices {
		if d.Device == 0 || d.Device == self.Device { // the phone, and this device
			continue
		}
		if err := s.sendFrame(ctx, d, sid, "hello", proto.Clone(hello).(*waE2E.DocumentMessage)); err != nil {
			failed = err
			s.log.Warn().Err(err).Uint16("device", d.Device).Msg("could not ask a linked device whether it is the server")
		} else {
			asked++
		}
	}
	s.log.Info().Int("linked", len(devices)).Int("asked", asked).Msg("looking for the server among the linked devices")
	if asked == 0 && failed != nil {
		c.fail(net.ErrClosed)
		return nil, fmt.Errorf("could not send anything to the other linked devices: %w", failed)
	}
	if asked == 0 {
		c.fail(net.ErrClosed)
		return nil, errors.New(noAnswer + ": " + NoneLinked)
	}

	answered := make(chan struct{})
	go func() {
		c.mu.Lock()
		for c.peer.IsEmpty() && c.err == nil {
			c.cond.Wait()
		}
		c.mu.Unlock()
		close(answered)
	}()
	select {
	case <-answered:
	case <-ctx.Done():
		c.fail(ctx.Err()) // also releases the waiter above
		return nil, errors.New(noAnswer + " over messages")
	}
	if c.peerJID().IsEmpty() {
		return nil, errors.New("message link closed before the server answered")
	}
	return c, nil
}

func msgYamuxConf(files bool) *yamux.Config {
	cfg := yamux.DefaultConfig()
	// The window is what a stream may send before the reader catches up. With
	// blobs it must hold several of them; over text it stays small, so little is
	// in the pipeline when a flow is abandoned.
	cfg.MaxStreamWindowSize = 512 << 10
	if files {
		cfg.MaxStreamWindowSize = blobWindow
	}
	cfg.KeepAliveInterval = 20 * time.Second
	// A write waits for the link's own window, which on a slow network is long.
	cfg.ConnectionWriteTimeout = 2 * time.Minute
	cfg.LogOutput = io.Discard
	return cfg
}

// yamuxMux adapts a yamux session (streams over a message link) to mux.
type yamuxMux struct {
	y    *yamux.Session
	mem  *muxMemory // what the client may make this end hold; nil = no limit
	gate *yamuxGate // lets small things pass large ones; nil = first come, first served
}

func (m yamuxMux) Open() (net.Conn, error) {
	st, err := m.y.OpenStream(context.Background())
	if err != nil {
		return nil, err
	}
	return &yamuxStream{Stream: st, gate: m.gate}, nil
}

func (m yamuxMux) Accept() (net.Conn, error) {
	st, err := m.y.AcceptStream()
	if err != nil {
		return nil, err
	}
	return &yamuxStream{Stream: st, gate: m.gate}, nil
}

func (m yamuxMux) Close() error          { return m.y.Close() }
func (m yamuxMux) Done() <-chan struct{} { return m.y.CloseChan() }

// yamuxStream gives a yamux stream TCP's close semantics: CloseWrite ends our
// direction, and Close resets the stream unless both directions already ended
// cleanly. The reset matters on a slow link: it stops the other end at once
// instead of letting it fill its window with data nobody will read.
type yamuxStream struct {
	*yamux.Stream
	sentFIN, gotEOF atomic.Bool
	gate            *yamuxGate
	sent            int // counted only with a gate
}

func (s *yamuxStream) Read(p []byte) (int, error) {
	n, err := s.Stream.Read(p)
	if err == io.EOF {
		s.gotEOF.Store(true)
	}
	return n, err
}

func (s *yamuxStream) CloseWrite() error {
	s.sentFIN.Store(true)
	return s.Stream.CloseWrite()
}

func (s *yamuxStream) Close() error {
	if s.sentFIN.Load() && s.gotEOF.Load() {
		return s.Stream.Close()
	}
	return s.Stream.Reset()
}
