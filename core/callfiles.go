package core

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// Files beside a call. A long download over a call is sped up by sending pieces of it as
// encrypted files on WhatsApp's media servers, while the rest goes on over the call. No
// message is sent for them: where a file is, and its key, travel inside the call. So
// it also works between two WhatsApp numbers, unlike the message link.
//
// The client opens one stream for this (kindFiles) when a call is up; a server that can
// do it answers fileYes. From then on the client asks for its flows by the lower-case
// letter of their kind, with a number of its own before the address. What the server sends
// on such a flow is cut in parts, each after 5 bytes: partData and its length, or partFile
// and the number of the file that belongs there. The rest is said on the first stream.
// Towards the server nothing changes: uploads go by the call alone.
//
// Each file costs the server's WhatsApp number an upload, so there are as few as can be:
// only for a flow that has already had a lot without a pause, in large pieces, few at once,
// and none for a while after anything goes wrong.
const (
	fileKind = 'a' - 'A' // makes a kind lower-case
	fileYes  = '+'

	partData = 'D'
	partFile = 'F'

	// From the server: a letter, the flow, the file and a length, then as many bytes.
	filePlace = 'P' // where the file is; flow 0 is the trial
	fileBytes = 'B' // the piece itself, as the file cannot be had
	// From the client: a letter and the file.
	fileGot    = 'g' // it is here
	fileUsed   = 'c' // and passed on, or not wanted any more
	fileFailed = 'f'

	fileAfter   = 3 << 20 // what a flow has by the call first
	fileFirst   = 1 << 20 // the size of a piece before the speed is known
	fileMin     = 512 << 10
	fileMax     = 4 << 20
	fileMoving  = 3 // files under way at once
	filePerFlow = 4 // files of one flow that the client has not passed on yet
	fileHeld    = 24 << 20
	fileHourly  = 200 // files in an hour, for all clients together
	// What may wait at the client behind files that have not arrived. More would use up
	// the windows of the session, and then nothing gets through, the files' own news either.
	fileBehind = 10 << 20
	filePart   = 32 << 10
)

// Variables, so that tests can shorten them.
var (
	fileSpan  = 3 * time.Second        // how long a file should take, which gives its size
	filePause = 300 * time.Millisecond // a flow with nothing to send for so long is not a long download
	fileSlow  = 5 * time.Second        // too long for a small one
	fileOff   = 10 * time.Minute       // no files after one that failed or was slow
	fileLimit = 30 * time.Second       // for one upload, or one download
)

// uploadFile puts data on WhatsApp's media servers and returns where it is.
func (s *Session) uploadFile(ctx context.Context, data []byte) ([]byte, error) {
	start := time.Now()
	up, err := s.wa.Upload(ctx, data, whatsmeow.MediaDocument)
	s.log.Info().Err(err).Int("bytes", len(data)).Dur("ms", time.Since(start)).Msg("sent a file beside the call")
	if err != nil {
		return nil, err
	}
	return proto.Marshal(blobDoc(up))
}

func (s *Session) downloadFile(ctx context.Context, place []byte) ([]byte, error) {
	var doc waE2E.DocumentMessage
	if err := proto.Unmarshal(place, &doc); err != nil {
		return nil, err
	}
	start := time.Now()
	data, err := s.wa.Download(ctx, &doc)
	s.log.Info().Err(err).Int("bytes", len(data)).Dur("ms", time.Since(start)).Msg("got a file beside the call")
	return data, err
}

// blobDoc is the message part that names an uploaded file.
func blobDoc(up whatsmeow.UploadResponse) *waE2E.DocumentMessage {
	return &waE2E.DocumentMessage{
		URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
		FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: proto.Uint64(up.FileLength),
		Mimetype: proto.String("application/octet-stream"),
	}
}

// fileCount counts the files that the server's number uploads.
type fileCount struct {
	mu   sync.Mutex
	hour int64
	n    int
}

// more counts one more, and reports whether it may be.
func (c *fileCount) more() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := time.Now().Unix() / 3600; now != c.hour {
		c.hour, c.n = now, 0
	}
	if c.n >= fileHourly {
		return false
	}
	c.n++
	return true
}

// fileSender is the server's side of one call session.
type fileSender struct {
	st     net.Conn
	count  *fileCount
	upload func(context.Context, []byte) ([]byte, error)
	ctx    context.Context // of the session
	stop   context.CancelFunc

	wmu sync.Mutex // one message at a time on st

	mu     sync.Mutex
	freed  *sync.Cond // the client passed a file on, or all is over
	proven bool       // a file has got through to this client
	trying uint32     // the trial under way, 0 without one
	off    time.Time  // no files before this
	last   uint32     // number given to a file
	moving int
	size   int // of the next piece
	files  map[uint32]*sentFile
}

type sentFile struct {
	flow  *fileFlow
	data  []byte // until it has arrived
	size  int
	since time.Time
	moved bool  // no longer under way
	at    int64 // what its flow had sent by the call when it was placed
}

func newFileSender(st net.Conn, count *fileCount, upload func(context.Context, []byte) ([]byte, error)) *fileSender {
	s := &fileSender{st: st, count: count, upload: upload, size: fileFirst, files: map[uint32]*sentFile{}}
	s.freed = sync.NewCond(&s.mu)
	s.ctx, s.stop = context.WithCancel(context.Background())
	return s
}

// serve hears what became of the files until the session ends.
func (s *fileSender) serve() {
	defer func() {
		s.stop()
		s.mu.Lock()
		s.freed.Broadcast()
		s.mu.Unlock()
	}()
	if _, err := s.st.Write([]byte{fileYes}); err != nil {
		return
	}
	var b [5]byte
	for {
		if _, err := io.ReadFull(s.st, b[:]); err != nil {
			return
		}
		s.heard(b[0], binary.BigEndian.Uint32(b[1:]))
	}
}

func (s *fileSender) heard(what byte, id uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == s.trying && id != 0 {
		s.trying = 0
		if s.proven = what == fileGot; !s.proven {
			s.off = time.Now().Add(fileOff)
		}
		return
	}
	f := s.files[id]
	if f == nil {
		return
	}
	if !f.moved {
		f.moved = true
		s.moving--
		if what == fileGot {
			took := time.Since(f.since)
			s.size = min(max(int(float64(f.size)*fileSpan.Seconds()/took.Seconds()), fileMin), fileMax)
			if took > fileSlow && f.size < 2*fileFirst {
				s.fail() // what waits behind such files would be there sooner without them
			}
		}
	}
	switch what {
	case fileGot:
		f.data = nil
	case fileUsed:
		delete(s.files, id)
		s.freed.Broadcast()
	case fileFailed:
		s.fail()
		go s.giveBytes(id)
	}
}

// fail keeps files off for a while. Call with mu held.
func (s *fileSender) fail() {
	s.proven, s.off = false, time.Now().Add(fileOff)
}

func (s *fileSender) say(what byte, flow, id uint32, body []byte) {
	b := make([]byte, 13, 13+len(body))
	b[0] = what
	binary.BigEndian.PutUint32(b[1:], flow)
	binary.BigEndian.PutUint32(b[5:], id)
	binary.BigEndian.PutUint32(b[9:], uint32(len(body)))
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, _ = s.st.Write(append(b, body...)) // an error ends serve too
}

// take reserves the place of one file for f and returns its size, 0 if f has to go on by
// the call. What was taken is given to send or giveBack.
func (s *fileSender) take(f *fileFlow) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.trying != 0 || time.Now().Before(s.off) {
		return 0
	}
	if !s.proven {
		if !s.count.more() {
			return 0
		}
		// Whether this client's network and number can have files is found out with one that
		// holds nothing, so that no download has to wait for the answer.
		s.last++
		s.trying = s.last
		go s.try(s.last)
		return 0
	}
	held, mine := s.moving*s.size, 0
	for _, o := range s.files {
		if o.moved {
			held += o.size
		}
		if o.flow == f {
			mine++
		}
	}
	if s.moving >= fileMoving || mine >= filePerFlow || held+s.size > fileHeld || !s.count.more() {
		return 0
	}
	s.moving++
	return s.size
}

func (s *fileSender) giveBack() {
	s.mu.Lock()
	s.moving--
	s.mu.Unlock()
}

func (s *fileSender) try(id uint32) {
	data := make([]byte, 1<<10)
	_, _ = rand.Read(data)
	ctx, cancel := context.WithTimeout(s.ctx, fileLimit)
	defer cancel()
	place, err := s.upload(ctx, data)
	if err != nil {
		s.heard(fileFailed, id)
		return
	}
	s.say(filePlace, 0, id, place)
}

// place gives data, for which f has a place, a number.
func (s *fileSender) place(f *fileFlow, data []byte) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last++
	s.files[s.last] = &sentFile{flow: f, data: data, size: len(data), since: time.Now(), at: f.plain}
	return s.last
}

func (s *fileSender) send(f *fileFlow, id uint32, data []byte) {
	ctx, cancel := context.WithTimeout(s.ctx, fileLimit)
	defer cancel()
	place, err := s.upload(ctx, data)
	if err != nil {
		s.heard(fileFailed, id)
		return
	}
	s.say(filePlace, f.n, id, place)
}

func (s *fileSender) giveBytes(id uint32) {
	s.mu.Lock()
	f := s.files[id]
	var data []byte
	if f != nil {
		data = f.data
	}
	s.mu.Unlock()
	if data != nil {
		s.say(fileBytes, f.flow.n, id, data)
	}
}

// room waits until more may be sent by the call, see fileBehind, and counts it for f.
func (s *fileSender) room(f *fileFlow, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.ctx.Err() == nil && !f.closed.Load() {
		// A flow that waits for no file itself goes on whatever the others do: one of them
		// may be an app that has paused its download.
		if mine, all := s.behind(f); mine == 0 || all <= fileBehind {
			break
		}
		s.freed.Wait()
	}
	f.plain += int64(n)
}

// behind is how much was sent after files that the client has not passed on, for one flow
// and for all. Call with mu held.
func (s *fileSender) behind(one *fileFlow) (mine, all int64) {
	first := map[*fileFlow]int64{}
	for _, o := range s.files {
		if at, ok := first[o.flow]; !ok || o.at < at {
			first[o.flow] = o.at
		}
	}
	for f, at := range first {
		all += f.plain - at
	}
	if at, ok := first[one]; ok {
		mine = one.plain - at
	}
	return mine, all
}

// fileFlow is a flow at the server whose bytes to the client may go as files.
type fileFlow struct {
	net.Conn
	s      *fileSender
	n      uint32 // the client's number for it
	plain  int64  // sent by the call; guarded by s.mu
	closed atomic.Bool

	mu    sync.Mutex // one part at a time
	sent  int        // since the last pause
	last  time.Time  // when the latest write was over
	buf   []byte     // the piece being filled for a file, nil without one
	want  int        // its size
	flush *time.Timer
	err   error
}

func (s *fileSender) newFlow(st net.Conn, n uint32) *fileFlow { return &fileFlow{Conn: st, s: s, n: n} }

func (f *fileFlow) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return 0, f.err
	}
	if f.buf == nil {
		// The time spent in here does not count: that is the line's doing.
		if !f.last.IsZero() && time.Since(f.last) > filePause {
			f.sent = 0
		}
		if f.sent += len(p); f.sent > fileAfter {
			if f.want = f.s.take(f); f.want > 0 {
				f.buf = make([]byte, 0, f.want+len(p))
				f.flush = time.AfterFunc(filePause, func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					f.flushBuf()
				})
			}
		}
	}
	if f.buf != nil {
		if f.buf = append(f.buf, p...); len(f.buf) >= f.want {
			f.flushBuf()
		}
	} else {
		f.byCall(p)
	}
	f.last = time.Now()
	if f.err != nil {
		return 0, f.err
	}
	return len(p), nil
}

// flushBuf sends what is in buf, as a file if it is worth one. Call with mu held.
func (f *fileFlow) flushBuf() {
	if f.buf == nil {
		return
	}
	buf := f.buf
	f.buf = nil
	f.flush.Stop()
	if len(buf) < fileMin || f.err != nil || f.closed.Load() {
		f.s.giveBack()
		f.byCall(buf)
		return
	}
	id := f.s.place(f, buf)
	f.part(partFile, id, nil)
	go f.s.send(f, id, buf)
}

func (f *fileFlow) byCall(p []byte) {
	for len(p) > 0 && f.err == nil {
		n := min(len(p), filePart)
		f.s.room(f, n)
		f.part(partData, uint32(n), p[:n])
		p = p[n:]
	}
}

func (f *fileFlow) part(what byte, n uint32, body []byte) {
	if f.err != nil {
		return
	}
	b := make([]byte, 5, 5+len(body))
	b[0] = what
	binary.BigEndian.PutUint32(b[1:], n)
	_, f.err = f.Conn.Write(append(b, body...))
}

func (f *fileFlow) CloseWrite() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushBuf()
	closeWrite(f.Conn)
	return f.err
}

// Close does not wait for the files: the client has their numbers, and says when it is
// done with them, also if it wants them no more.
func (f *fileFlow) Close() error {
	f.closed.Store(true)
	f.s.mu.Lock()
	f.s.freed.Broadcast() // for a write that waits in room
	f.s.mu.Unlock()
	err := f.Conn.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.buf != nil {
		f.buf = nil
		f.flush.Stop()
		f.s.giveBack()
	}
	return err
}

// fileReceiver is the client's side of one call session.
type fileReceiver struct {
	m        mux // the session that it belongs to
	st       net.Conn
	download func(context.Context, []byte) ([]byte, error)
	ctx      context.Context // of the session
	stop     context.CancelFunc

	wmu sync.Mutex // one message at a time on st

	mu    sync.Mutex
	last  uint32
	flows map[uint32]*fileReader

	tried  func(ok bool) // is told whether a file can get here
	failed atomic.Bool   // it could not
}

// openFiles asks the server over m for files beside the call, and receives them until the
// session ends.
func (c *Client) openFiles(m mux) {
	if c.CallOnly || c.download == nil {
		return
	}
	st, err := m.Open()
	if err != nil {
		return
	}
	defer st.Close()
	var yes [1]byte
	_ = st.SetDeadline(time.Now().Add(callSetupTimeout))
	if writeHeader(st, kindFiles, "1") != nil {
		return
	}
	if _, err := io.ReadFull(st, yes[:]); err != nil || yes[0] != fileYes {
		return // an older server, or one without WhatsApp
	}
	_ = st.SetDeadline(time.Time{})
	r := &fileReceiver{m: m, st: st, download: c.download, flows: map[uint32]*fileReader{}}
	r.tried = func(ok bool) {
		r.failed.Store(!ok)
		c.state("files", map[bool]string{true: "work", false: "fail"}[ok])
	}
	r.ctx, r.stop = context.WithCancel(context.Background())
	defer r.stop()
	c.files.Store(r)
	defer func() {
		if c.files.CompareAndSwap(r, nil) { // else there is a new call already
			c.state("files", "off")
		}
	}()
	c.state("files", "on")
	var h [13]byte
	for {
		if _, err := io.ReadFull(st, h[:]); err != nil {
			return
		}
		flow, id, n := binary.BigEndian.Uint32(h[1:]), binary.BigEndian.Uint32(h[5:]), binary.BigEndian.Uint32(h[9:])
		if n > 2*fileMax {
			return
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(st, body); err != nil {
			return
		}
		switch h[0] {
		case filePlace:
			go r.fetch(flow, id, body)
		case fileBytes:
			r.arrived(flow, id, body)
		}
	}
}

func (r *fileReceiver) fetch(flow, id uint32, place []byte) {
	if flow != 0 && r.flow(flow) == nil {
		r.say(fileUsed, id)
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, fileLimit)
	defer cancel()
	data, err := r.download(ctx, place)
	if flow == 0 && r.ctx.Err() == nil { // the trial
		r.tried(err == nil)
	}
	if err != nil || len(data) > 2*fileMax {
		r.say(fileFailed, id)
		return
	}
	r.say(fileGot, id)
	if flow != 0 {
		r.arrived(flow, id, data)
	}
}

func (r *fileReceiver) flow(n uint32) *fileReader {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flows[n]
}

func (r *fileReceiver) arrived(flow, id uint32, data []byte) {
	f := r.flow(flow)
	if f == nil || !f.put(id, data) {
		r.say(fileUsed, id)
	}
}

func (r *fileReceiver) say(what byte, id uint32) {
	b := [5]byte{what}
	binary.BigEndian.PutUint32(b[1:], id)
	r.wmu.Lock()
	defer r.wmu.Unlock()
	_, _ = r.st.Write(b[:])
}

// fileReader is a flow at the client whose bytes from the server may come as files.
type fileReader struct {
	net.Conn
	r *fileReceiver
	n uint32

	head  [5]byte // of the part being read, and how much of it is here
	got   int
	left  int    // of a part that came by the call
	file  uint32 // the file being read, 0 without one
	data  []byte // what is left of it, nil until it is here
	until atomic.Int64

	mu     sync.Mutex
	files  map[uint32][]byte // arrived and not begun
	begun  uint32            // the file taken from there last, 0 when it is read
	moved  chan struct{}     // closed and renewed when one arrives
	closed bool
}

func (r *fileReceiver) newFlow(st net.Conn) *fileReader {
	f := &fileReader{Conn: st, r: r, files: map[uint32][]byte{}, moved: make(chan struct{})}
	r.mu.Lock()
	r.last++
	f.n = r.last
	r.flows[f.n] = f
	r.mu.Unlock()
	return f
}

// address is addr as the server is told it, with the flow's number.
func (f *fileReader) address(addr string) string {
	return strconv.FormatUint(uint64(f.n), 10) + " " + addr
}

// put takes a file in, and reports whether it is still wanted.
func (f *fileReader) put(id uint32, data []byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	f.files[id] = data
	close(f.moved)
	f.moved = make(chan struct{})
	return true
}

func (f *fileReader) Read(p []byte) (int, error) {
	for {
		switch {
		case len(p) == 0:
			return 0, nil
		case f.file != 0:
			if f.data == nil {
				if err := f.wait(); err != nil {
					return 0, err
				}
			}
			n := copy(p, f.data)
			if f.data = f.data[n:]; len(f.data) == 0 {
				f.r.say(fileUsed, f.file)
				f.file, f.data = 0, nil
				f.mu.Lock()
				f.begun = 0
				f.mu.Unlock()
			}
			if n > 0 {
				return n, nil
			}
		case f.left > 0:
			n, err := f.Conn.Read(p[:min(len(p), f.left)])
			if f.left -= n; f.left > 0 && err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return n, err
		default:
			n, err := f.Conn.Read(f.head[f.got:])
			if f.got += n; f.got < len(f.head) {
				if err == io.EOF && f.got > 0 {
					err = io.ErrUnexpectedEOF
				}
				if err != nil {
					return 0, err
				}
				continue
			}
			f.got = 0
			num := binary.BigEndian.Uint32(f.head[1:])
			switch f.head[0] {
			case partData:
				f.left = int(num)
			case partFile:
				f.file = num
			default:
				return 0, errors.New("a part of an unknown kind")
			}
		}
	}
}

// wait returns when the file that is due is here.
func (f *fileReader) wait() error {
	var late <-chan time.Time
	if at := f.until.Load(); at != 0 {
		t := time.NewTimer(time.Until(time.Unix(0, at)))
		defer t.Stop()
		late = t.C
	}
	for {
		f.mu.Lock()
		data, ok := f.files[f.file]
		if ok {
			delete(f.files, f.file)
			f.begun = f.file
		}
		moved, closed := f.moved, f.closed
		f.mu.Unlock()
		switch {
		case closed:
			return net.ErrClosed
		case ok:
			f.data = data
			return nil
		}
		select {
		case <-moved:
		case <-late:
			return os.ErrDeadlineExceeded
		case <-f.r.ctx.Done():
			return io.ErrUnexpectedEOF
		}
	}
}

func (f *fileReader) SetDeadline(t time.Time) error {
	f.keep(t)
	return f.Conn.SetDeadline(t)
}

func (f *fileReader) SetReadDeadline(t time.Time) error {
	f.keep(t)
	return f.Conn.SetReadDeadline(t)
}

// keep notes the deadline for the next wait; one that has begun keeps its own.
func (f *fileReader) keep(t time.Time) {
	if t.IsZero() {
		f.until.Store(0)
	} else {
		f.until.Store(t.UnixNano())
	}
}

func (f *fileReader) CloseWrite() error {
	closeWrite(f.Conn)
	return nil
}

func (f *fileReader) Close() error {
	f.r.mu.Lock()
	delete(f.r.flows, f.n)
	f.r.mu.Unlock()
	f.mu.Lock()
	files, begun := f.files, f.begun
	if !f.closed {
		f.closed, f.files = true, nil
		close(f.moved)
	}
	f.mu.Unlock()
	err := f.Conn.Close()
	for id := range files {
		f.r.say(fileUsed, id)
	}
	if begun != 0 {
		f.r.say(fileUsed, begun)
	}
	return err
}
