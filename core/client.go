package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"github.com/polymorfa/hypermeow/types"
	meowcaller "github.com/purpshell/meowcaller"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"
)

// Mode is how the tunnel travels through WhatsApp.
type Mode string

const (
	ModeCall  Mode = "call"  // inside a video call: fastest, lowest delay
	ModeFiles Mode = "files" // messages, with bulk data as files on WhatsApp's media servers
	ModeText  Mode = "text"  // messages only: works wherever WhatsApp chat works

	// With an access code, without WhatsApp:
	ModeHTTPS Mode = "https" // straight to the server, on port 443
	ModeDNS   Mode = "dns"   // on the port of DNS: straight to the server, or in DNS queries
)

// Client keeps a tunnel to a server up and opens flows through it.
type Client struct {
	s      *Session
	target string
	other  bool // the server is on another number, not the client's own
	mode   atomic.Value

	serverDev atomic.Int32 // own-number mode: the linked device that is the server, once known

	kick chan struct{} // see NetworkChanged
	back chan struct{} // see NetworkBack

	// Used only by Run and RunAuto, one at a time.
	fails  int   // tries in a row that failed or did not last, see retryDelay
	fatal  error // makes reconnecting pointless
	roam   bool  // this is RunAuto,
	letIn  bool  // it had one by WhatsApp since the server refused its access code
	wasUp  bool  // it had a tunnel up already,
	joined bool  // and it has connected to WhatsApp

	// The way without WhatsApp, if the client has an access code.
	dns       *dnsTarget
	resolvers atomic.Value // []string, see SetResolvers
	level     atomic.Value // string: the level ModeHTTPS or ModeDNS is running at
	// DNSDirect, if set, is the server's own address ("ip" or "ip:port"), for
	// when it is not at the address its domain gives.
	DNSDirect string

	mu      sync.Mutex
	denied  bool       // no server takes the access code any more
	refused error      // the server has ended this device's access, or has no place for it
	own     *dnsTarget // the key that it got by WhatsApp in this run
	mux     mux
	link    *callConn // call mode: lives as long as its mux, across redials

	// Up and Down count payload bytes sent and received through the tunnel.
	Up, Down atomic.Int64

	// TakeCode says that this client may join by WhatsApp and get a key, for lack of one or
	// in place of one that it got before. OnState("code", key) brings it, to be kept and
	// given to SetDNS the next time; also when an access code was exchanged for it.
	TakeCode bool
	// Model is what this device is called in the server's lists, and Replace the
	// KeyInfo.ID of the one whose place it takes when all are taken, see JoinFull.
	Model, Replace string
	// Before is the key or code that was in use before the access code given to SetDNS, for
	// when that one works once and is not taken.
	Before string

	// Joining is a file for the key that this device asks to join with, until the server's
	// answer is heard, so that a code is not lost when it is restarted in between.
	Joining string

	// Patient keeps it trying where nothing has worked yet, instead of saying so and
	// ending: for a start that nobody looks at.
	Patient bool

	// CallOnly keeps long downloads over a call from being sped up with files, see callfiles.go.
	CallOnly bool
	download func(context.Context, []byte) ([]byte, error)
	files    atomic.Pointer[fileReceiver] // while the server offers them

	// OnState, if set, is told about tunnel state changes: "connecting", "up",
	// "reconnecting" (detail says why the tunnel dropped), "notice" (detail
	// "update-server" or "update-client": the two builds differ; "unlinked":
	// WhatsApp has removed this device, and the access code goes on alone; or
	// "ask-number": no admin has let in the WhatsApp number of this device, so it
	// only gets in by its key), "code" (see TakeCode), "badcode" (the access code
	// cannot be used, detail is JoinUsed or JoinExpired), "files" (detail: "on", the
	// server can speed up long downloads over this call with files; "work" or "fail",
	// what the first one showed; "off", the call is over), and "fallback" (see RunAuto).
	OnState func(state, detail string)

	// AppOf, if set, says which app of this device has a flow that comes from the
	// VPN interface, by a number; see Used.
	AppOf func(network string, from, to netip.AddrPort) int
	used  useTable

	// Log is the session's, or nowhere for a client without one.
	Log zerolog.Logger
}

// NewClient returns a client that tunnels through the server linked to target, a
// phone number. An empty target means the session's own number (one-number
// mode). A server on another number must have this client's number on its list.
func (s *Session) NewClient(target string) *Client { return NewClient(s, target) }

// NewClient is Session.NewClient for a session that may be nil: a client that
// has no WhatsApp link and reaches its server through the DNS tunnel alone
// (see SetDNS).
func NewClient(s *Session, target string) *Client {
	c := &Client{s: s, target: target, kick: make(chan struct{}, 1), back: make(chan struct{}, 1)}
	if s == nil {
		return c
	}
	c.Log, c.download = s.log, s.downloadFile
	if digits(target) == "" || digits(target) == s.Phone() {
		c.target = "+" + s.Phone()
		c.ownNumber()
	} else {
		c.other = true
		s.calls.RingFilter = nil // a session may have served an own-number client before
	}
	return c
}

// ownNumber sets up calling a server on the client's own account. Such a call
// rings every device of the account (WhatsApp insists), but it is meant only for
// the server, so the others are dismissed as soon as it is placed:
//   - The phone always: it cannot be the server, and it would otherwise show an
//     incoming call from yourself each time the tunnel connects.
//   - Every device but the server, once a device has answered as the server; it
//     is remembered across runs. Until then other linked devices keep ringing.
func (c *Client) ownNumber() {
	self := c.s.wa.Store.GetLID().User
	if b, err := os.ReadFile(c.s.path + ".server"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			c.serverDev.Store(int32(n))
		}
	}
	c.s.calls.RingFilter = func(d types.JID) bool {
		if d.User != self {
			return true
		}
		known := c.serverDev.Load()
		return d.Device != 0 && (known == 0 || int32(d.Device) == known)
	}
}

// learnServer records which device answered, or forgets it (0) when the device
// that used to answer no longer does.
func (c *Client) learnServer(device int32) {
	if c.other || c.serverDev.Swap(device) == device { // only in own-number mode
		return
	}
	if device == 0 {
		_ = os.Remove(c.s.path + ".server")
		return
	}
	_ = os.WriteFile(c.s.path+".server", []byte(strconv.Itoa(int(device))+"\n"), 0o600)
}

func digits(phone string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, phone)
}

// ErrDown is returned by Dial while no tunnel is up.
var ErrDown = errors.New("tunnel is down")

// UnavailableError reports that a mode could not be established at all, as
// opposed to a tunnel that was up and dropped. The network probably blocks it.
type UnavailableError struct {
	Mode   Mode
	Reason string
	// NoAnswer means the trouble is the server, not the network: it is not
	// running, is not a server at all, or does not accept this number. Another
	// mode would fare no better.
	NoAnswer bool
}

// noAnswer starts every reason that makes an UnavailableError a NoAnswer.
const noAnswer = "the server did not answer"

// ErrOwnNumberOnly is returned for files or text mode with a server on another
// number: messages between two accounts would show up in their chats.
var ErrOwnNumberOnly = errors.New("files and text modes only work with a server on your own WhatsApp number; with a server on another number only video call mode exists")

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("%s mode unavailable: %s", e.Mode, e.Reason)
}

// Dial opens a flow to addr ("host:port") through the tunnel. network is "tcp" or
// "udp"; a UDP conn's writes and reads are whole datagrams. The connect is
// optimistic: a refused destination shows up as the first read failing.
func (c *Client) Dial(network, addr string) (net.Conn, error) {
	return c.dialFor(User{App: UseNobody}, network, addr)
}

// dialFor is Dial that counts the flow as the use of an app or a device.
func (c *Client) dialFor(who User, network, addr string) (net.Conn, error) {
	c.mu.Lock()
	m := c.mux
	c.mu.Unlock()
	if m == nil {
		return nil, ErrDown
	}
	st, err := m.Open()
	if err != nil {
		return nil, err
	}
	kind := byte(kindTCP)
	switch network {
	case "udp":
		kind = kindUDP
	case "speed":
		kind = kindSpeed
	case "manage":
		kind = kindManage
	case "hello":
		kind = kindHello
	case "tune":
		kind = kindTune
	}
	if r := c.files.Load(); r != nil && r.m == m && (kind == kindTCP || kind == kindSpeed && strings.HasPrefix(addr, speedFiles)) {
		f := r.newFlow(st)
		kind, addr, st = kind+fileKind, f.address(addr), f
	}
	if err := writeHeader(st, kind, addr); err != nil {
		st.Close()
		return nil, err
	}
	counted := &meter{Conn: st, c: c}
	if who.App != UseNobody {
		counted.use = c.used.flow(who, addr)
	}
	st = counted
	if kind == kindUDP {
		return &udpStream{Conn: st}, nil
	}
	return st, nil
}

// meter counts a flow's bytes into the client's totals.
type meter struct {
	net.Conn
	c   *Client
	use *useMeter // nil if it is not counted for anybody
}

func (m *meter) Close() error {
	if m.use != nil {
		m.use.close()
	}
	return m.Conn.Close()
}

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.Conn.Read(p)
	m.c.Down.Add(int64(n))
	if m.use != nil {
		m.use.down(n)
	}
	return n, err
}

func (m *meter) Write(p []byte) (int, error) {
	n, err := m.Conn.Write(p)
	m.c.Up.Add(int64(n))
	if m.use != nil {
		m.use.up(p[:n])
	}
	return n, err
}

func (m *meter) CloseWrite() error {
	closeWrite(m.Conn)
	return nil
}

// udpStream frames datagrams on a stream.
type udpStream struct {
	net.Conn
	wmu sync.Mutex
}

func (u *udpStream) Write(p []byte) (int, error) {
	b := make([]byte, 2+len(p))
	b[0], b[1] = byte(len(p)>>8), byte(len(p))
	copy(b[2:], p)
	u.wmu.Lock()
	defer u.wmu.Unlock()
	if _, err := u.Conn.Write(b); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (u *udpStream) Read(p []byte) (int, error) {
	return readDatagram(u.Conn, p)
}

func (c *Client) state(state, detail string) {
	e := c.Log.Info().Str("state", state).Str("detail", detail)
	if state == "up" && c.access() != nil {
		e = e.Str("level", c.DNSLevel())
	}
	e.Msg("tunnel")
	if c.OnState != nil {
		c.OnState(state, detail)
	}
}

// WithFiles reports whether long downloads can have files beside the call now.
func (c *Client) WithFiles() bool {
	r := c.files.Load()
	return r != nil && !r.failed.Load()
}

// FilesAvailable reports whether this network lets WhatsApp upload media, which
// files mode needs.
func (c *Client) FilesAvailable(ctx context.Context) bool {
	if c.s == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := c.s.wa.Upload(ctx, make([]byte, 1024), whatsmeow.MediaDocument)
	return err == nil
}

// Run keeps a tunnel in the given mode up until ctx ends, reconnecting whenever
// it drops. If the mode cannot be established even once it returns an
// *UnavailableError, so the caller can offer another mode.
func (c *Client) Run(ctx context.Context, mode Mode) error {
	switch {
	case mode.byCode():
		if c.dns == nil {
			return errors.New("this mode needs an access code of the server")
		}
		return c.run(ctx, mode)
	case c.s == nil:
		return errors.New("this mode needs WhatsApp to be linked")
	}
	c.settleNumber(ctx)
	if c.other && mode != ModeCall {
		return ErrOwnNumberOnly
	}
	return c.run(ctx, mode)
}

// settleNumber finds out whether the server's number is the user's own, typed in another
// form than WhatsApp keeps it in.
func (c *Client) settleNumber(ctx context.Context) {
	if !c.other {
		return
	}
	if to, err := c.s.canonical(ctx, c.target); err == nil && to.User == c.s.Phone() {
		c.other, c.target = false, "+"+c.s.Phone()
		c.ownNumber()
	}
}

func (c *Client) run(ctx context.Context, mode Mode) error {
	shown := mode
	if mode == modeDirect {
		shown = ModeHTTPS // until it is up, see runCode
	}
	c.fatal = nil // of the way tried before
	c.mode.Store(shown)
	whatsapp := !mode.byCode()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	unlinked := make(chan struct{}) // never closes for a client without WhatsApp
	if whatsapp {
		unlinked = c.s.unlinked
		// Being removed from Linked devices ends it like a stop does.
		go func() {
			select {
			case <-unlinked:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	everUp := false
	detail := ""
	tries := 0
	for ctx.Err() == nil {
		switch {
		case !everUp && !c.wasUp:
			c.state("connecting", string(shown))
		case detail != "": // else RunAuto has said so
			c.state("reconnecting", detail)
		}
		var up bool
		began := time.Now()
		switch mode {
		case ModeCall:
			up, detail = c.runCall(ctx)
		case ModeHTTPS, ModeDNS, modeDirect:
			up, detail = c.runCode(ctx, mode)
		default:
			up, detail = c.runMsg(ctx, mode == ModeFiles)
		}
		if ctx.Err() != nil {
			break
		}
		if !up {
			c.Log.Info().Str("mode", string(shown)).Str("reason", detail).Msg("did not connect")
		}
		if err := c.refusal(); err != nil {
			c.fatal = err
		}
		if c.fatal != nil {
			c.dropMux()
			return c.fatal
		}
		if c.roam && up {
			c.wasUp, c.letIn = true, c.letIn || whatsapp
			tries = 0
		}
		if c.roam && detail == networkChanged {
			c.fails = 0
			c.dropMux()
			if c.wasUp {
				c.state("reconnecting", detail)
			}
			return errAgain
		}
		if !up && !everUp && detail != networkChanged && (c.roam || !c.Patient) {
			// Blocked media shows itself clearly; anything vaguer (no answer in
			// time) gets a second try before the mode is declared unusable.
			if tries++; tries >= 2 || mode == modeDirect || strings.Contains(detail, "media_lost") {
				return &UnavailableError{Mode: mode, Reason: detail, NoAnswer: strings.HasPrefix(detail, noAnswer)}
			}
		}
		if c.roam && !up && everUp {
			if tries++; tries >= 3 {
				return errAgain
			}
		}
		everUp = everUp || up
		// A connection that held is retried at once when it drops. One that
		// keeps failing, or keeps dying young, is retried less and less often:
		// every try is a call placed on the account, and a server that is down
		// must not turn into hundreds of them.
		if up && time.Since(began) >= time.Minute {
			c.fails = 0
		} else {
			c.fails++
		}
		wait := retryDelay(c.fails)
		if !whatsapp {
			wait = min(wait, codeRetry)
		}
		switch {
		case detail == networkChanged:
			c.fails, wait = 0, 0 // the new network is there: use it now
		case whatsapp && !c.s.online():
			// WhatsApp itself is out of reach, so no call is being placed at
			// all: keep looking for the network instead of backing off.
			c.fails, wait = 0, retryDelay(0)
		}
		c.pause(ctx, wait)
		if ctx.Err() != nil {
			break
		}
		// Whatever dropped the tunnel may have been a network change, which also
		// leaves the connection to WhatsApp silently dead, and the next call
		// travels over it. A fresh one costs a second or two.
		if whatsapp {
			c.s.refresh(ctx)
		}
	}
	c.dropMux()
	select {
	case <-unlinked:
		return ErrUnlinked
	default:
		return ctx.Err()
	}
}

// SetDNS gives the client an access code, which makes ModeHTTPS and ModeDNS available.
func (c *Client) SetDNS(code string) error {
	t, err := parseDNSCode(code)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.dns = t
	c.mu.Unlock()
	return nil
}

// access is the access code or key in use, nil without one.
func (c *Client) access() *dnsTarget {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dns
}

// Manage asks the server about its clients: what is one of those that admin.manage has, and
// name whom it is about, a name or a WhatsApp number. Only admins may, and "admin" and
// "user" only the server's own account. Anybody may ask about their own devices: "me", "move"
// (a code to move to another device by), and "drop" with the id of one. The tunnel must be up.
func (c *Client) Manage(what, name string) (ManageReply, error) {
	var r ManageReply
	st, err := c.Dial("manage", strings.TrimSpace(what+" "+name))
	if err != nil {
		return r, err
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(40 * time.Second))
	b, err := io.ReadAll(io.LimitReader(st, 1<<20))
	var late net.Error
	live, _ := c.liveMux()
	switch {
	case len(b) == 0 && live != nil && !(errors.As(err, &late) && late.Timeout()):
		return r, ErrOldServer // it broke the stream off at once, and the tunnel is still up
	case err != nil || len(b) == 0:
		return r, errors.New("the server did not answer; try again")
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, errors.New("the server's answer was cut off; try again")
	}
	return r, r.err()
}

// ErrOldServer is what Manage gets from a server that does not know it.
var ErrOldServer = errors.New("the server runs an older version, which cannot do this yet: update it")

// SetResolvers tells the client the network's DNS servers ("ip" or
// "ip:port") where it cannot find them out itself (on Android), or to make it
// use particular ones. With none set, the system's and the network's gateways
// are tried.
func (c *Client) SetResolvers(list []string) { c.resolvers.Store(slices.Clone(list)) }

// DNSLevel returns the level ModeHTTPS or ModeDNS connected at (see LevelDirect and
// the others), or "".
func (c *Client) DNSLevel() string {
	level, _ := c.level.Load().(string)
	return level
}

// connecting returns the context in which a tunnel is set up. It ends after
// limit, or when the network changes: the attempt is then pointless, being tied
// to a network that is gone. moved ends the context and reports whether that
// was why; call it before anything else reads c.kick.
func (c *Client) connecting(ctx context.Context, limit time.Duration) (sctx context.Context, moved func() bool) {
	sctx, cancel := context.WithTimeout(ctx, limit)
	kicked := make(chan bool, 1)
	go func() {
		select {
		case <-c.kick:
			cancel()
			kicked <- true
		case <-sctx.Done():
			kicked <- false
		}
	}()
	return sctx, sync.OnceValue(func() bool {
		cancel()
		return <-kicked
	})
}

// Login connects to WhatsApp, trying again until it works, ctx ends, or
// WhatsApp says the device is not linked (any more).
func (c *Client) Login(ctx context.Context) error {
	for fails := 1; ; fails++ {
		sctx, moved := c.connecting(ctx, 90*time.Second)
		err := c.s.Connect(sctx)
		if moved() && err != nil {
			fails = 0
		}
		switch {
		case err == nil, errors.Is(err, ErrUnlinked), errors.Is(err, ErrNotPaired):
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		}
		c.s.wa.Disconnect() // so that the next try starts afresh
		c.state("reconnecting", NoWhatsApp+err.Error())
		// Not before a ban is over, either.
		held := time.Until(time.Unix(c.s.holdOff.Load(), 0))
		select {
		case <-time.After(max(retryDelay(fails), held)):
		case <-c.kick:
			fails = 0
		case <-c.back:
			fails = 0
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// NoWhatsApp starts the detail of a "reconnecting" state that Login reports.
const NoWhatsApp = "cannot reach WhatsApp: "

// byCode reports whether the mode uses the access code and not WhatsApp.
func (m Mode) byCode() bool { return m == ModeHTTPS || m == ModeDNS || m == modeDirect }

// runCode is runCall for the modes that use the access code.
func (c *Client) runCode(ctx context.Context, mode Mode) (up bool, reason string) {
	c.dropMux()
	resolvers, _ := c.resolvers.Load().([]string)
	if len(resolvers) == 0 {
		resolvers = allDNS()
	}
	sctx, moved := c.connecting(ctx, 2*time.Minute)
	t := c.access() // hello can change it at any time
	dial := func() (mux, string, error) {
		return dnsDial(sctx, t, dnsServers(resolvers), c.DNSDirect, mode)
	}
	m, level, err := dial()
	var no *JoinError
	for tries := 0; err == nil && t.once; tries++ {
		m, err = nil, c.joinByCode(sctx, m, t)
		if err == nil {
			t = c.access()
		}
		// Without an answer the code may be used up already: ask again, with the same key.
		if err == nil || !errors.As(err, &no) && tries < 2 && sctx.Err() == nil {
			m, level, err = dial()
		}
	}
	if errors.Is(err, ErrDNSDenied) && t.once {
		if !errors.As(err, &no) {
			no = &JoinError{Why: JoinExpired} // the server does not know it any more
			err = no
		}
		c.state("badcode", no.Why)
		if CheckDNSCode(c.Before) == nil && !IsOnceCode(c.Before) {
			_ = c.SetDNS(c.Before)
			t = c.access()
			if m, level, err = dial(); errors.Is(err, ErrDNSDenied) {
				err = no // that says more
			}
		} else if c.s != nil {
			c.mu.Lock()
			c.dns = nil // what is left is WhatsApp
			c.mu.Unlock()
		}
	}
	if moved() {
		if m != nil {
			m.Close()
		}
		return false, networkChanged
	}
	if errors.As(err, &no) || errors.Is(err, ErrDNSDenied) {
		c.fatal = err
	}
	if errors.Is(err, ErrDNSDenied) {
		c.mu.Lock()
		c.denied = true
		c.mu.Unlock()
		c.letIn = false
	}
	if err != nil {
		if mode == modeDirect {
			return false, err.Error()
		}
		return false, noAnswer + ": " + err.Error()
	}
	c.level.Store(level)
	c.setMux(m, nil)
	go c.checkVersion()
	go c.hello(m, c.s, t, true)
	c.settled()
	if mode = ModeDNS; level == LevelDirect || level == LevelTCP {
		mode = ModeHTTPS
	}
	c.mode.Store(mode)
	c.state("up", string(mode))
	if c.s != nil && !c.joined {
		kctx, stop := context.WithCancel(ctx)
		kept := make(chan struct{})
		go func() {
			defer close(kept)
			if errors.Is(c.s.stayLinked(kctx, c.s.briefly), ErrUnlinked) {
				c.state("notice", "unlinked") // while there is internet to link it again with
			}
		}()
		defer func() { stop(); <-kept }() // WhatsApp may be what comes next
	}
	select {
	case <-m.Done():
		c.dropMux()
		return true, "the session ended"
	case <-c.kick:
		return true, networkChanged
	case <-ctx.Done():
		return true, "stopped"
	}
}

// settled forgets a network change reported while the tunnel was being set
// up: the tunnel was set up on the network there is now.
func (c *Client) settled() {
	select {
	case <-c.kick:
	default:
	}
}

// networkChanged is why a tunnel was dropped on purpose by NetworkChanged.
const networkChanged = "the network changed"

// NetworkChanged tells the client that the device has just moved to another
// network (Wi-Fi to mobile data, say). The call in progress is bound to the
// old one and would only be found dead seconds later; this replaces it at once,
// or ends a wait between reconnection attempts.
func (c *Client) NetworkChanged() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// NetworkBack tells the client that the network it was on is there again after
// a gap. A tunnel that survived the gap is left alone; a client that is waiting
// to try again tries now.
func (c *Client) NetworkBack() {
	select {
	case c.back <- struct{}{}:
	default:
	}
}

// OwnNumber reports whether the server is on the client's own WhatsApp number.
func (c *Client) OwnNumber() bool { return !c.other }

// codeRetry is the longest wait between tries with an access code. They cost next to
// nothing, and the server or the network may be back at any moment.
const codeRetry = 10 * time.Second

// retryDelay is how long to wait before reconnecting after fails attempts in a
// row that failed or did not last: two seconds at first, five minutes at most.
func retryDelay(fails int) time.Duration {
	steps := []time.Duration{2, 2, 5, 10, 20, 40, 80, 160, 300}
	return steps[min(max(fails, 0), len(steps)-1)] * time.Second
}

func (c *Client) setMux(m mux, link *callConn) {
	c.mu.Lock()
	c.mux, c.link = m, link
	c.mu.Unlock()
}

// liveMux returns the current stream session if it is still alive.
func (c *Client) liveMux() (mux, *callConn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mux == nil {
		return nil, nil
	}
	select {
	case <-c.mux.Done():
		return nil, nil
	default:
		return c.mux, c.link
	}
}

func (c *Client) dropMux() {
	c.mu.Lock()
	m, link := c.mux, c.link
	c.mux, c.link = nil, nil
	c.mu.Unlock()
	if m != nil {
		m.Close()
	}
	if link != nil {
		link.Close()
	}
}

// stallSeconds is how long a call may deliver nothing before it is replaced.
const stallSeconds = 9

// callSetupTimeout bounds how long a call may take to carry its first data.
const callSetupTimeout = 25 * time.Second

// runCall places one call and serves flows over it until the call or the stream
// session ends. It reports whether the tunnel was up, and why it stopped. A
// stream session that is still alive when the call drops is kept, so the next
// call resumes it and open connections only stall.
func (c *Client) runCall(ctx context.Context) (up bool, reason string) {
	return c.placeCall(ctx, true)
}

// placeCall is runCall; relearn says whether a server device that turns out to
// be gone or silent may be looked up again and called once more.
func (c *Client) placeCall(ctx context.Context, relearn bool) (up bool, reason string) {
	sctx, moved := c.connecting(ctx, 2*time.Minute)
	defer func() {
		if !up && moved() {
			reason = networkChanged
		}
	}()
	opts := meowcaller.CallOptions{Video: true}
	target := c.target
	if c.other {
		to, err := c.s.canonical(sctx, c.target)
		if err != nil {
			return false, noAnswer + ": " + err.Error()
		}
		target = "+" + to.User
		// A server on another number only answers a call it was told to expect.
		if err := c.knock(sctx, to); err != nil {
			return false, "could not reach the server's number: " + err.Error()
		}
	} else {
		// On the user's own number the call goes to the server's device alone,
		// so that the phone never hears of it: the official app cannot take a
		// call from its own number (see meowcaller.CallOptions.Device).
		device := c.serverDev.Load()
		if device == 0 {
			found, err := c.s.findServer(sctx)
			if err != nil {
				return false, err.Error()
			}
			c.learnServer(int32(found))
			device, relearn = int32(found), false // just asked: nothing newer to learn
		}
		opts.Device = uint16(device)
	}
	call, err := c.s.calls.CallWithOptions(sctx, target, opts)
	if errors.Is(err, meowcaller.ErrNoSuchDevice) && relearn {
		// The server was linked again and is another device now.
		c.learnServer(0)
		if moved() {
			return false, networkChanged
		}
		return c.placeCall(ctx, false)
	}
	if err != nil {
		return false, err.Error()
	}
	// Hang up before returning, or the server keeps a dead call.
	defer call.Hangup()

	m, link := c.liveMux()
	resumed := m != nil
	if resumed {
		link.attach(call)
	} else {
		c.dropMux()
		link = newCallConn(call)
	}

	ended := make(chan string, 1)
	call.OnEnd(func(reason string) { ended <- "call ended: " + reason })
	ready := make(chan struct{})
	var once sync.Once
	call.OnReady(func() { once.Do(func() { close(ready) }) })

	setup := time.NewTimer(callSetupTimeout)
	defer setup.Stop()
	select {
	case <-ready:
	case reason := <-ended:
		if relearn && !strings.Contains(reason, "media_lost") {
			c.learnServer(0) // refused: perhaps that device is not the server any more
		}
		return false, reason
	case <-setup.C:
		if !c.other && relearn && call.AnsweredBy().IsEmpty() {
			// The device remembered as the server did not answer. Perhaps the
			// server now runs on another linked device: ask again who it is.
			c.learnServer(0)
			_ = call.Hangup()
			if !resumed {
				link.Close()
			}
			if moved() {
				return false, networkChanged
			}
			return c.placeCall(ctx, false)
		}
		if call.AnsweredBy().IsEmpty() {
			return false, noAnswer + " the call"
		}
		return false, "the call was answered but did not connect"
	case <-sctx.Done():
		return false, "stopped"
	}

	if !resumed {
		// Media "ready" only means the relay answered; the handshake proves data
		// reaches the server and back.
		hctx, cancel := context.WithTimeout(sctx, callSetupTimeout)
		m, err = dialQUIC(hctx, link)
		cancel()
		if err != nil {
			link.Close()
			if call.AnsweredBy().IsEmpty() {
				return false, noAnswer + " the call"
			}
			return false, "no data got through the call"
		}
		c.setMux(m, link)
		go link.logStats(ctx, c.s.log, m)
		go c.checkVersion()
		go c.hello(m, c.s, c.access(), false)
		go c.openFiles(m)
	}
	c.learnServer(int32(call.AnsweredBy().Device))
	if moved() {
		return true, networkChanged
	}
	c.settled()
	c.state("up", string(ModeCall))

	// Both ends send a keepalive every few seconds, so silence means the path is
	// gone (a network change, typically) even though nothing reported an error.
	// Redialing at once beats waiting for the stream session to time out, and
	// the session survives to be resumed.
	stalled := make(chan struct{})
	over := make(chan struct{})
	defer close(over)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		last, quiet := link.rxBytes.Load(), 0
		for {
			select {
			case <-tick.C:
				if now := link.rxBytes.Load(); now != last {
					last, quiet = now, 0
				} else if quiet++; quiet >= stallSeconds {
					close(stalled)
					return
				}
			case <-over:
				return
			}
		}
	}()

	select {
	case reason := <-ended:
		return true, reason
	case <-stalled:
		return true, "no data from the server"
	case <-c.kick:
		return true, networkChanged
	case <-m.Done():
		c.dropMux()
		return true, "tunnel session timed out"
	case <-ctx.Done():
		// Leaving for good. Close the session while the call can still carry
		// the goodbye: a server that only sees the call end keeps the session
		// for a while, in case this is a drop and we come back.
		c.dropMux()
		// ponytail: the goodbye is one packet queued behind the call's media
		// sender, with no way to ask whether it left; a moment is enough.
		time.Sleep(300 * time.Millisecond)
		return true, "stopped"
	}
}

// knock tells a server on another number to expect our call, and gives the
// message a moment to arrive before the call does.
func (c *Client) knock(ctx context.Context, to types.JID) error {
	msg := &waE2E.Message{Conversation: proto.String(knockText(time.Now()))}
	if _, err := c.s.wa.SendMessage(ctx, to, msg); err != nil {
		return err
	}
	select {
	case <-time.After(2 * time.Second):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// runMsg serves flows over a message link until it ends.
func (c *Client) runMsg(ctx context.Context, files bool) (up bool, reason string) {
	c.dropMux()
	sctx, moved := c.connecting(ctx, callSetupTimeout)
	m, err := c.s.dialMsg(sctx, files)
	if moved() {
		if m != nil {
			m.Close()
		}
		return false, networkChanged
	}
	if err != nil {
		return false, err.Error()
	}
	c.setMux(m, nil)
	go c.checkVersion()
	go c.hello(m, c.s, c.access(), false)
	mode := ModeText
	if files {
		mode = ModeFiles
	}
	c.settled()
	c.state("up", string(mode))
	select {
	case <-m.Done():
		c.dropMux()
		return true, "message link closed"
	case <-c.kick:
		return true, networkChanged
	case <-ctx.Done():
		return true, "stopped"
	}
}
