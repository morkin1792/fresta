// Package core tunnels TCP and UDP flows through WhatsApp. A client and a server
// are two linked devices; flows travel as multiplexed streams over a link between
// them (a video call's media channel by default).
package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/store"
	"github.com/polymorfa/hypermeow/store/sqlstore"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	waLog "github.com/polymorfa/hypermeow/util/log"
	signallog "github.com/polymorfa/libsignal-protocol-go/logger"
	meowcaller "github.com/purpshell/meowcaller"
	"github.com/purpshell/meowcaller/relay"
	"github.com/rs/zerolog"

	_ "modernc.org/sqlite"
)

// SetRelayBackpressure chooses what happens when the relay hop cannot keep up.
// With block, sends wait for SCTP window space; without, they queue up to
// maxBacklog bytes and are dropped beyond it. Call before any call starts.
func SetRelayBackpressure(block bool, maxBacklog uint64) {
	relay.BlockWrite = block
	meowcaller.VideoCongestionBufferedBytes = maxBacklog
}

// The backlog bounds memory, not speed: it counts bytes in flight too, so a small
// value would cap throughput at about backlog/RTT. QUIC's congestion control
// keeps the real queue short.
func init() {
	SetRelayBackpressure(false, 4<<20)
	// The Signal library prints decrypt hiccups straight to standard output;
	// they are expected here (the message link resends) and only confuse.
	var quiet signallog.Loggable = quietSignal{}
	signallog.Setup(&quiet)
}

type quietSignal struct{}

func (quietSignal) Debug(string, string)   {}
func (quietSignal) Info(string, string)    {}
func (quietSignal) Warning(string, string) {}
func (quietSignal) Error(string, string)   {}
func (quietSignal) Configure(string)       {}

// Session is one linked WhatsApp device.
type Session struct {
	path  string // of the session database
	db    *sqlstore.Container
	wa    *whatsmeow.Client
	calls *meowcaller.Client
	log   zerolog.Logger

	// Message links by session id, and the server's hook for new ones.
	msgMu     sync.Mutex
	msgConns  map[string]*msgConn
	msgAccept func(*msgConn)

	// Server: call links by client device, so a redial resumes its session.
	linkMu sync.Mutex
	links  map[string]*callConn

	http    *http.Client // for requests outside the WhatsApp connection; nil = the default one
	current atomic.Bool  // the current WhatsApp Web version has been fetched
	numbers sync.Map     // typed digits -> types.JID as WhatsApp knows the number
	names   sync.Map     // typed digits -> knownNames, see identities

	unlinked     chan struct{} // closed when WhatsApp says this device was removed
	unlinkedOnce sync.Once
	holdOff      atomic.Int64 // unix time before which reconnect leaves WhatsApp alone

	offerGate atomic.Pointer[func(meowcaller.IncomingOffer) bool] // set while serving
	knocks    atomic.Pointer[knocks]                              // set while serving
	adm       atomic.Pointer[admin]                               // set while serving
}

// Open loads (or creates) the session stored at dbPath. It does not connect.
func Open(ctx context.Context, dbPath string, log zerolog.Logger) (*Session, error) {
	// On Linux this program makes its own connections to WhatsApp: to mark
	// their sockets in VPN mode, and to resolve names where the machine's DNS
	// servers cannot be reached. On Android the system's dialling and resolver
	// are kept, with the app's hook on each socket.
	var dialer interface {
		Dial(network, addr string) (net.Conn, error)
		DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	}
	var hc *http.Client
	switch {
	case SocketMark != 0 || runtime.GOOS == "linux":
		dialer = &waDialer{marked: SocketMark != 0}
	case SocketControl != nil:
		dialer = &net.Dialer{Timeout: 30 * time.Second, Control: socketControl()}
	}
	if dialer != nil {
		hc = &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}}
	}
	container, err := sqlstore.New(ctx, "sqlite",
		"file:"+dbPath+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", waLog.Zerolog(log).Sub("db"))
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("load device: %w", err)
	}
	wa := whatsmeow.NewClient(device, waLog.Zerolog(log).Sub("wa"))
	// A newly linked device is offered the account's chat history. This program
	// has no use for it, and it should not sit on a server.
	wa.ManualHistorySyncDownload = true
	// meowcaller must install its call handlers before the client connects.
	s := &Session{
		path: dbPath, db: container, wa: wa, log: log, msgConns: map[string]*msgConn{}, links: map[string]*callConn{},
		unlinked: make(chan struct{}), http: hc,
	}
	wa.AddEventHandler(func(evt any) {
		// After any of these the library does not reconnect by itself.
		switch e := evt.(type) {
		case *events.LoggedOut:
			// An error, so that it is in the log of a server too: it says who ended the login.
			log.Error().Stringer("reason", e.Reason).Int("code", int(e.Reason)).Bool("while_connecting", e.OnConnect).Msg("WhatsApp removed this device")
			s.unlinkedOnce.Do(func() { close(s.unlinked) })
		case *events.TemporaryBan: // knocking on the door only makes it worse
			s.hold(max(e.Expire, 10*time.Minute))
		case *events.StreamReplaced:
			// Another program uses this very session: each connection throws the
			// other one out, so coming straight back would go on for ever.
			s.hold(5 * time.Minute)
			log.Warn().Msg("another fresta is using this session file; stop one of them")
		case *events.ClientOutdated:
			s.current.Store(false) // fetch the version again before the next try
		}
	})
	// Incoming calls are somebody really calling this WhatsApp number unless a
	// running server recognises a tunnel client; anything else is left untouched
	// so the phone rings as usual.
	opts := []meowcaller.Option{meowcaller.WithLogger(log), meowcaller.WithOfferGate(func(o meowcaller.IncomingOffer) bool {
		gate := s.offerGate.Load()
		return gate != nil && (*gate)(o)
	})}
	if dialer != nil {
		wa.SetSOCKSProxy(dialer) // not a proxy: just our dialer, for chat and media
	}
	opts = append(opts, meowcaller.WithMediaPacketConn(func(relay *net.UDPAddr) (net.PacketConn, error) {
		return newRelaySock(relay, log)
	}))
	s.calls = meowcaller.NewClient(wa, opts...)
	wa.AddEventHandler(s.onMessage)
	return s, nil
}

// Paired reports whether the session is linked to an account.
func (s *Session) Paired() bool { return s.wa.Store.ID != nil }

// Phone returns the linked account's phone number, digits only.
func (s *Session) Phone() string {
	if !s.Paired() {
		return ""
	}
	return s.wa.Store.ID.User
}

// Unlink removes this device from the WhatsApp account. The session must be
// connected.
func (s *Session) Unlink(ctx context.Context) error { return s.wa.Logout(ctx) }

// canonical returns the WhatsApp account behind a phone number as a person
// types it. WhatsApp's own form of a number is not always its digits: many
// Brazilian mobiles, for one, are registered without the 9 that is dialled
// today, and a message or call to the typed digits then reaches nobody.
func (s *Session) canonical(ctx context.Context, phone string) (types.JID, error) {
	d := digits(phone)
	if v, ok := s.numbers.Load(d); ok {
		return v.(types.JID), nil
	}
	typed := types.NewJID(d, types.DefaultUserServer)
	res, err := s.wa.IsOnWhatsApp(ctx, []string{"+" + d})
	if err != nil {
		return typed, nil // cannot ask right now: the digits are the best guess
	}
	for _, r := range res {
		if r.IsIn && !r.JID.IsEmpty() {
			s.numbers.Store(d, r.JID.ToNonAD())
			return r.JID.ToNonAD(), nil
		}
	}
	return types.EmptyJID, fmt.Errorf("+%s is not on WhatsApp", d)
}

// identities returns every name WhatsApp may give the account behind a typed
// phone number: the digits as typed, its own form of the number, and the
// account's LID. A sender is that account if it carries any of them.
func (s *Session) identities(phone string) (ids []string) {
	d := digits(phone)
	if v, ok := s.names.Load(d); ok {
		if known := v.(knownNames); known.until.IsZero() || time.Now().Before(known.until) {
			return known.ids
		}
	}
	ids = []string{d}
	complete := false
	defer func() {
		// Any stranger's message can lead here. An answer with something
		// missing is kept for a moment too, so that a flood of them does not
		// become a flood of questions to WhatsApp, each holding up the others.
		if known := (knownNames{ids: ids}); complete || s.online() {
			if !complete {
				known.until = time.Now().Add(time.Minute)
			}
			s.names.Store(d, known)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	jid, err := s.canonical(ctx, d)
	if err != nil {
		return ids
	}
	ids = append(ids, jid.User)
	if lid, err := s.lidUser(ctx, jid.User); err == nil {
		ids = append(ids, lid)
		complete = true
	}
	return ids
}

type knownNames struct {
	ids   []string
	until time.Time // ask again then; zero = never
}

// online reports whether the connection to WhatsApp is up.
func (s *Session) online() bool { return s.wa.IsConnected() && s.wa.IsLoggedIn() }

// lidUser resolves a phone number to the user part of its WhatsApp LID, the
// identity calls arrive under.
func (s *Session) lidUser(ctx context.Context, phone string) (string, error) {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, phone)
	jid := types.NewJID(digits, types.DefaultUserServer)
	if lid, err := s.wa.Store.LIDs.GetLIDForPN(ctx, jid); err == nil && !lid.IsEmpty() {
		return lid.User, nil
	}
	info, err := s.wa.GetUserInfo(ctx, []types.JID{jid})
	if err != nil {
		return "", err
	}
	for _, ui := range info {
		if !ui.LID.IsEmpty() {
			return ui.LID.User, nil
		}
	}
	return "", fmt.Errorf("%s is not on WhatsApp", phone)
}

// refresh replaces the connection to WhatsApp with a new one and waits for it.
// After a network change the old connection can stay silently dead for minutes
// before the library notices; nothing gets through until then.
func (s *Session) refresh(ctx context.Context) {
	if s.wa.IsConnected() {
		s.wa.ResetConnection()
	} else {
		go s.reconnect(ctx)
	}
	deadline := time.After(20 * time.Second)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case <-tick.C:
			if i > 4 && s.wa.IsConnected() && s.wa.IsLoggedIn() { // not before the old one is gone
				return
			}
		case <-deadline:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (s *Session) hold(d time.Duration) { s.holdOff.Store(time.Now().Add(d).Unix()) }

// reconnect connects to WhatsApp if nothing else is doing so. The library
// reconnects by itself after a network error, but gives up for good after a
// temporary ban, an outdated version or another program taking the session.
func (s *Session) reconnect(ctx context.Context) {
	if time.Now().Unix() < s.holdOff.Load() {
		return
	}
	s.fetchVersion(ctx)
	if ctx.Err() != nil {
		return
	}
	if err := s.dial(ctx); err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
		s.log.Warn().Err(err).Msg("could not reconnect to WhatsApp")
	}
}

// dial opens the connection to WhatsApp. ctx ends the attempt, which can hang for
// minutes on a network that swallows packets, but not a connection that is up.
func (s *Session) dial(ctx context.Context) error {
	dctx, cancel := context.WithCancel(s.wa.BackgroundEventCtx)
	defer context.AfterFunc(ctx, cancel)()
	return s.wa.ConnectContext(dctx)
}

// keepConnected calls reconnect whenever WhatsApp has been out of reach for a
// minute or two, until ctx ends.
func (s *Session) keepConnected(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for down := 0; ; {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
		if s.online() {
			down = 0
		} else if down++; down >= 2 {
			s.reconnect(ctx)
		}
	}
}

// Linked reports whether the session stored at dbPath is linked to a WhatsApp
// account. A file alone does not say: one is left behind by a linking that
// was abandoned, and by a device that was removed from the account.
func Linked(dbPath string) bool { return LinkedNumber(dbPath) != "" }

// LinkedNumber returns the number (digits) of the account, or "" if there is none.
func LinkedNumber(dbPath string) string {
	if _, err := os.Stat(dbPath); err != nil {
		return ""
	}
	s, err := Open(context.Background(), dbPath, zerolog.Nop())
	if err != nil {
		return ""
	}
	defer s.Discard()
	if !s.Paired() {
		return ""
	}
	return s.Phone()
}

// Discard disconnects and closes the session's database for good; the session
// cannot be used afterwards. For when its files are about to be removed.
func (s *Session) Discard() {
	s.wa.Disconnect()
	_ = s.db.Close()
}

// Close disconnects from WhatsApp.
func (s *Session) Close() { s.wa.Disconnect() }

// ErrUnlinked reports that WhatsApp no longer knows this device: the user
// removed it from Linked devices, or WhatsApp did (it does when the phone stays
// offline for about two weeks). The session has to be linked again.
var ErrUnlinked = errors.New("this device was removed from WhatsApp's linked devices (WhatsApp does that by itself when one is not used for about 30 days, or when the phone stays offline for about 14); it has to be linked again")

// Unlinked reports whether WhatsApp has removed this device. The session is of no use
// then, also not for linking again: that takes a new one.
func (s *Session) Unlinked() bool {
	select {
	case <-s.unlinked:
		return true
	default:
		return false
	}
}

// How often a login is used, at the least, by a client that can do without it.
var (
	loginRest = 3 * 24 * time.Hour // how long it may rest
	loginLook = 6 * time.Hour      // how often to see whether that is over
	loginWait = time.Minute        // before the first look: not while a tunnel is new
)

// stayLinked uses the login now and then, as WhatsApp removes one that is not used for
// about 30 days: it would be gone on the very network where nothing else works. It ends
// with ctx, or with ErrUnlinked if WhatsApp has removed it already. use is briefly.
func (s *Session) stayLinked(ctx context.Context, use func(context.Context) error) error {
	for look := time.After(loginWait); ; look = time.After(loginLook) {
		select {
		case <-look:
		case <-ctx.Done():
			return ctx.Err()
		}
		if !s.rested() {
			continue
		}
		if err := use(ctx); errors.Is(err, ErrUnlinked) {
			return err
		}
	}
}

// KeepLinked is one look of that, for when no client runs: the system calls for it every
// few hours. It must not run beside anything else that uses the session.
func (s *Session) KeepLinked(ctx context.Context) error {
	if !s.Paired() || !s.rested() {
		return nil
	}
	return s.briefly(ctx)
}

// rested reports whether it is time to use the login again.
func (s *Session) rested() bool {
	fi, err := os.Stat(s.usedPath())
	return (err != nil || time.Since(fi.ModTime()) >= loginRest) && time.Now().Unix() >= s.holdOff.Load()
}

// briefly connects to WhatsApp for a moment.
func (s *Session) briefly(ctx context.Context) error {
	err := s.login(ctx, func() error { return s.wa.ConnectContext(ctx) })
	if err == nil {
		s.log.Info().Msg("connected to WhatsApp for a moment, so that this device stays linked")
		select { // what has come in meanwhile is taken
		case <-time.After(10 * time.Second):
		case <-ctx.Done():
		}
	}
	s.wa.Disconnect()
	return err
}

// usedPath is a file that is written at each login.
func (s *Session) usedPath() string { return s.path + ".used" }

// ErrNotPaired is returned by Connect for a session that was never linked.
var ErrNotPaired = errors.New("session is not linked to a WhatsApp account")

// Connect logs a linked session in.
func (s *Session) Connect(ctx context.Context) error {
	if !s.Paired() {
		return ErrNotPaired
	}
	return s.login(ctx, func() error {
		if err := s.dial(ctx); !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			return err
		}
		return nil // a run that has just ended had not disconnected yet
	})
}

// Link links the session to a WhatsApp account and returns once that is done, or
// with an error when WhatsApp stops offering codes (after about two and a half
// minutes). There are two ways to link, and both can run at once:
//
//   - QR: each code to display for scanning arrives through onQR (nil to skip).
//   - Typed code: for a phone number received on phones, WhatsApp issues a short
//     code the user types on the phone; it arrives through onCode. This is the
//     only way when the phone itself runs this program and cannot scan its own
//     screen, and it is the only way that needs the number.
func (s *Session) Link(ctx context.Context, onQR func(qr string), phones <-chan string, onCode func(code string)) error {
	err := s.login(ctx, func() error {
		qr, err := s.wa.GetQRChannel(ctx)
		if err != nil {
			return err
		}
		if err := s.dial(ctx); err != nil {
			return err
		}
		ready := false // a typed code can only be asked for once the first QR exists
		phone := ""
		for {
			select {
			case evt, ok := <-qr:
				switch {
				case !ok || evt.Event == "success":
					return nil
				case evt.Event != "code":
					return fmt.Errorf("linking ended: %s", evt.Event)
				}
				ready = true
				if onQR != nil {
					onQR(evt.Code)
				}
			case p := <-phones:
				phone, phones = p, nil
			case <-ctx.Done():
				return ctx.Err()
			}
			if ready && phone != "" {
				code, err := s.wa.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
				if err != nil {
					return fmt.Errorf("request linking code: %w", err)
				}
				onCode(code)
				phone = ""
			}
		}
	})
	if err != nil {
		s.wa.Disconnect() // a failed attempt must leave the session ready for the next
	} else {
		_ = os.Remove(s.path + ".server") // which device the server was on another account; see learnServer
	}
	return err
}

// fetchVersion asks WhatsApp Web for its current version, once. The library's
// built-in one goes stale and the login is then refused (405 client outdated).
// Not done when the session is opened: opening must not wait on a network that
// may not reach WhatsApp at all.
func (s *Session) fetchVersion(ctx context.Context) {
	if s.current.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	v, err := whatsmeow.GetLatestVersion(ctx, s.http)
	if err != nil {
		s.log.Warn().Err(err).Msg("could not fetch current WhatsApp Web version; using built-in")
		return
	}
	store.SetWAVersion(*v)
	s.current.Store(true)
}

func (s *Session) login(ctx context.Context, connect func() error) error {
	s.fetchVersion(ctx)
	ready := make(chan struct{}, 8)
	refused := make(chan string, 1)
	id := s.wa.AddEventHandler(func(evt any) {
		switch e := evt.(type) {
		case *events.Connected:
			select {
			case ready <- struct{}{}:
			default:
			}
		case *events.LoggedOut: // s.unlinked reports it
		case *events.TemporaryBan:
			// Not e.String(): its guess at the reason is about messages, not this.
			why := "WhatsApp has temporarily banned this number"
			if e.Expire > 0 {
				why += "; the ban ends in " + e.Expire.Round(time.Minute).String()
			}
			trySend(refused, why)
		case events.PermanentDisconnect:
			trySend(refused, "WhatsApp refused the connection: "+e.PermanentDisconnectDescription())
		}
	})
	defer s.wa.RemoveEventHandler(id)

	if err := connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	// After pairing the server drops the connection once (515) and whatsmeow
	// reconnects with the new credentials, so wait for the authenticated state.
	deadline := time.After(60 * time.Second)
	for !(s.wa.IsConnected() && s.wa.IsLoggedIn()) {
		select {
		case <-ready:
		case <-s.unlinked:
			return ErrUnlinked
		case why := <-refused:
			return errors.New(why)
		case <-deadline:
			s.wa.Disconnect() // connected but not logged in: the next try needs a new connection
			return errors.New("timed out waiting for WhatsApp login")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	_ = os.WriteFile(s.usedPath(), []byte(time.Now().Format(time.RFC3339)+"\n"), 0o600)
	return nil
}

func trySend(ch chan<- string, v string) {
	select {
	case ch <- v:
	default:
	}
}
