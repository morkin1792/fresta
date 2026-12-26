// Package mobile is the Android binding of the tunnel (built with gomobile).
package mobile

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"fresta/core"
)

// Listener receives events on arbitrary threads. Its methods must not call back
// into the Tunnel synchronously (Stop waits for the last event to be delivered).
type Listener interface {
	// OnState reports the tunnel's state:
	//   "connecting"   detail = mode
	//   "up"           detail = mode; with "https" and "dns", DNSLevel says how exactly
	//   "reconnecting" detail = why the tunnel dropped
	//   "unavailable"  detail = "<mode>|<files usable: true/false>|<reason>"; the tunnel has stopped
	//   "stopped"      detail = error text, or "" for a normal stop
	//   "noserver"     detail = what happened: the server did not answer (not running, not a
	//                  server, or this number is not allowed); the tunnel has stopped and
	//                  another mode would not help
	//   "denied"       the server does not accept this phone's key or access code (any more);
	//                  the tunnel has stopped. detail is as with "badcode", or ""
	//   "badcode"      the access code that works once was not taken, and is of no use now:
	//                  detail = "used" (by another device) or "expired"
	//   "full"         the client has all the devices it may have; detail = one per line, as
	//                  Manage gives them. SetReplace says which one goes; the tunnel has stopped
	//   "gone"         this phone had access, which was moved to another device or removed;
	//                  the tunnel has stopped, and its key is of no use now
	//   "code"         detail = this phone's own key, to give to Start from now on
	//   "linked"       WhatsApp is linked; Link goes on to get this phone's key
	//   "files"        in a call: detail "on" or "work" = long downloads can have files beside
	//                  it; "fail" or "off" = they have none
	//   "unlinked"     this phone was removed from WhatsApp's linked devices; the tunnel
	//                  has stopped and the app must link again
	//   "speed"        detail = "<download Mbps>|<upload Mbps>|<delay ms>", or "" if the test failed
	//   "notice"       detail = "update-server" or "update-client": the app and the server are
	//                  different versions and that side is the older one; or "unlinked": this
	//                  phone was removed from WhatsApp's linked devices, and the tunnel goes on
	//                  with the access code; or "ask-number": no admin has let in the WhatsApp
	//                  number that this phone is linked to
	OnState(state, detail string)
	// OnCode delivers the linking code to show the user.
	OnCode(code string)
	// BindSocket is handed every socket the tunnel opens toward the outside,
	// before it is used, so the app can tie it to one network of the phone
	// (Network.bindSocket). It is called often and on arbitrary threads: it
	// must be quick and must never throw. Doing nothing is fine.
	BindSocket(fd int)
	// AppOf says which app has a connection that comes from the VPN interface: its
	// Android uid, -2 for a device on the phone's hotspot, or -1. It is called for each one, on arbitrary threads, and
	// must never throw.
	AppOf(udp bool, from string, fromPort int, to string, toPort int) int
	// OnNetwork reports whether ip is this phone's address on a network that it is a
	// guest of (Wi-Fi, mobile data), and not on its own hotspot. It must never throw.
	OnNetwork(ip string) bool
}

// Tunnel is the app's handle on the WhatsApp session and the VPN tunnel.
type Tunnel struct {
	dir string
	l   Listener

	openMu sync.Mutex // serializes opening the session, which can take seconds
	mu     sync.Mutex
	s      *core.Session
	log    zerolog.Logger // what the user can share when something goes wrong
	client *core.Client
	ctx    context.Context // of the running tunnel
	cancel context.CancelFunc
	done   chan struct{}
	gone   *atomic.Bool  // set if Stop gave up waiting for this run to end
	last   chan struct{} // closed when the latest run that uses WhatsApp is over

	cancelLink context.CancelFunc // of the Link call in progress, if any
	keepStop   func()             // ends the KeepLinked call in progress and waits for that; nil if none

	tunStop   func()         // takes the VPN interface in use off the tunnel
	resolvers []string       // the network's DNS servers, for DNS mode
	wireGuard string         // see SetWireGuard
	model     string         // see SetDevice
	replace   string         // see SetReplace
	before    string         // see SetBefore
	callOnly  bool           // see SetCallOnly
	sharePort int            // HTTP proxy port for other devices; 0 = off
	shareL    []net.Listener // the proxies' listeners while they run
}

// SocksSharePort is where other devices find the SOCKS5 proxy while sharing is on.
const SocksSharePort = 1080

// SocksLocalPort is the SOCKS5 proxy for this phone alone, offered when the
// tunnel runs without a VPN interface.
const SocksLocalPort = 1081

// WireGuardPort is where, in the same case, a WireGuard app finds its server
// (see SetWireGuard).
const WireGuardPort = 1082

// stopGrace is how long Stop waits for an orderly shutdown.
const stopGrace = 3 * time.Second

// NewTunnel creates the handle. dataDir is the app's private files directory.
func NewTunnel(dataDir string, l Listener) *Tunnel {
	core.SocketControl = l.BindSocket
	return &Tunnel{dir: dataDir, l: l}
}

// session returns the open session, opening it on first use.
func (t *Tunnel) session() (*core.Session, error) {
	t.openMu.Lock()
	defer t.openMu.Unlock()
	t.mu.Lock()
	s := t.s
	t.mu.Unlock()
	if s != nil && !s.Unlinked() { // one that is, is of no use for linking again
		return s, nil
	}
	// A small log the user can share when something goes wrong; reset each launch.
	f, err := os.OpenFile(filepath.Join(t.dir, "fresta.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	zerolog.TimeFieldFormat = "15:04:05.000"
	log := zerolog.New(f).Level(zerolog.InfoLevel).With().Timestamp().Logger()
	s, err = core.Open(context.Background(), filepath.Join(t.dir, "client.db"), log)
	if err != nil {
		f.Close()
		return nil, err
	}
	t.mu.Lock()
	t.s, t.log = s, log
	t.mu.Unlock()
	return s, nil
}

// Linked reports whether this device is linked to a WhatsApp account.
func (t *Tunnel) Linked() bool {
	s, err := t.session()
	return err == nil && s.Paired()
}

// Phone returns the linked WhatsApp number (digits only), or "".
func (t *Tunnel) Phone() string {
	s, err := t.session()
	if err != nil {
		return ""
	}
	return s.Phone()
}

// Link links this device to phone's WhatsApp account. The code to type into
// WhatsApp arrives through Listener.OnCode; Link returns when the link is done,
// or with an error when the code expired or the number was refused.
//
// With takeCode it then gets this phone its key, by OnState("code", key), so that it can
// also connect without WhatsApp: "linked" says that this has begun, and CancelLink goes on
// without. serverPhone is as for Start.
func (t *Tunnel) Link(phone, serverPhone string, takeCode bool) error {
	s, err := t.session()
	if err != nil {
		return err
	}
	if s.Paired() {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.mu.Lock()
	t.cancelLink = cancel
	t.mu.Unlock()
	defer func() {
		cancel()
		t.mu.Lock()
		t.cancelLink = nil
		t.mu.Unlock()
	}()
	phones := make(chan string, 1)
	phones <- phone
	err = s.Link(ctx, nil, phones, t.l.OnCode)
	if err == nil && takeCode {
		t.l.OnState("linked", "")
		c := core.NewClient(s, serverPhone)
		t.mu.Lock()
		c.Model, c.Joining = t.model, filepath.Join(t.dir, "joining")
		t.mu.Unlock()
		c.OnState = t.l.OnState
		c.FetchKey(ctx)
	}
	s.Close() // stay disconnected until the tunnel starts
	return err
}

// CancelLink abandons a Link in progress (the user wants to change the number);
// that Link call then returns an error.
func (t *Tunnel) CancelLink() {
	t.mu.Lock()
	cancel := t.cancelLink
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Unlink removes this device from the WhatsApp account and forgets the session.
func (t *Tunnel) Unlink() error {
	t.Stop()
	t.StopKeeping()
	s, err := t.session()
	if err != nil {
		return err
	}
	ctx := context.Background()
	if s.Paired() {
		if err := s.Connect(ctx); err == nil {
			_ = s.Unlink(ctx) // best effort: the files are removed either way
		}
	}
	s.Discard()
	t.mu.Lock()
	t.s = nil
	t.mu.Unlock()
	for _, name := range []string{"client.db", "client.db-wal", "client.db-shm"} {
		if err := os.Remove(filepath.Join(t.dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// KeepLinked is for the system to call every few hours, also while no tunnel runs:
// WhatsApp removes a linked device that is not used for about 30 days. When the login
// has rested for three days it connects to WhatsApp for a moment, which takes some seconds.
// It returns true if WhatsApp has removed this phone already.
func (t *Tunnel) KeepLinked() (unlinked bool, err error) {
	s, err := t.session()
	if err != nil || !s.Paired() {
		return false, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	t.mu.Lock()
	busy := t.keepStop != nil
	if t.last != nil {
		select {
		case <-t.last:
		default:
			busy = true // a tunnel has the session, and sees to this by itself
		}
	}
	if busy {
		t.mu.Unlock()
		return false, nil
	}
	t.keepStop = func() { cancel(); <-done }
	t.mu.Unlock()
	err = s.KeepLinked(ctx)
	t.mu.Lock()
	t.keepStop = nil
	t.mu.Unlock()
	close(done)
	if errors.Is(err, core.ErrUnlinked) {
		return true, nil
	}
	return false, err
}

// StopKeeping ends a KeepLinked call in progress.
func (t *Tunnel) StopKeeping() {
	t.mu.Lock()
	stop := t.keepStop
	t.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// Start brings the tunnel up in the background and routes the VPN interface
// tunFd through it. serverPhone is empty when the server is linked to the same
// number (the usual setup); a server on another number must have this one on its
// list. sharePort, if not 0, opens an HTTP proxy on
// that port for other devices (hotspot clients) to use. Start owns tunFd
// from the moment it is called, and closes it on every path. Progress arrives
// through Listener.OnState.
//
// tunFd is the VPN interface, which Start takes over; or -1 to run the tunnel
// without one. Android runs one VPN at a time, so this is how another VPN app
// can be used through the tunnel: it connects by the SOCKS5 proxy that is then
// offered on 127.0.0.1:SocksLocalPort.
//
// mode is "call", "files" or "text" (through WhatsApp, which must be linked),
// "https" or "dns" (with dnsCode, the server's access code; WhatsApp is not touched), or
// "auto": the best way that works, looked for again whenever the network changes
// (see core.Client.RunAuto). "ask" is "auto" that ends as "unavailable" when the
// first try finds that calls do not work, for the user to choose what to do.
// dnsCode may be given with the WhatsApp modes too; it then only tells the server who
// this is. takeCode says that this phone may get a key over WhatsApp, by OnState("code", key):
// there is none, or it is one that it got before. patient goes on trying also if nothing
// works at first: for when the user has not just asked for it.
func (t *Tunnel) Start(tunFd int, mode, serverPhone, dnsCode string, takeCode, patient bool, sharePort int) error {
	auto := mode == "auto" || mode == "ask"
	byCode := mode == string(core.ModeHTTPS) || mode == string(core.ModeDNS)
	hasDNS := (auto || byCode) && core.CheckDNSCode(dnsCode) == nil
	var s *core.Session
	var err error
	switch {
	case byCode:
		err = core.CheckDNSCode(dnsCode)
	case auto:
		if s, err = t.session(); err != nil || !s.Paired() {
			s, err = nil, nil
			if !hasDNS {
				err = errors.New("neither is WhatsApp linked nor an access code set")
			}
		}
	default:
		if s, err = t.session(); err == nil && !s.Paired() {
			err = errors.New("not linked to WhatsApp yet")
		}
	}
	if err != nil {
		if tunFd >= 0 {
			_ = os.NewFile(uintptr(tunFd), "tun").Close()
		}
		return err
	}
	t.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.mu.Lock()
	t.sharePort = sharePort
	log := t.log
	t.mu.Unlock()
	c := core.NewClient(s, serverPhone)
	c.Log = log // without WhatsApp too
	c.TakeCode, c.Patient = takeCode, patient
	t.mu.Lock()
	c.Model, c.Replace, c.Before, t.replace = t.model, t.replace, t.before, ""
	c.Joining, c.CallOnly = filepath.Join(t.dir, "joining"), t.callOnly
	t.mu.Unlock()
	c.AppOf = func(network string, from, to netip.AddrPort) int {
		app := t.l.AppOf(network == "udp", from.Addr().String(), int(from.Port()), to.Addr().String(), int(to.Port()))
		if app < 0 && app != core.UseShared {
			return core.UseUnknown
		}
		return app
	}
	if hasDNS || s != nil && core.CheckDNSCode(dnsCode) == nil {
		_ = c.SetDNS(dnsCode) // checked above
		t.mu.Lock()
		c.SetResolvers(t.resolvers)
		t.mu.Unlock()
	}
	// A run that Stop gave up on reports nothing more: the app was already told
	// it stopped, and may have started another.
	gone := new(atomic.Bool)
	say := func(state, detail string) {
		if !gone.Load() {
			t.l.OnState(state, detail)
		}
	}
	c.OnState = say
	t.mu.Lock()
	t.client, t.ctx, t.cancel, t.done, t.gone = c, ctx, cancel, done, gone
	var prev chan struct{} // a run that Stop gave up on may still be using the session,
	var keepStop func()    // and so may KeepLinked
	if s != nil {
		prev, t.last = t.last, done
		keepStop = t.keepStop
	}
	t.mu.Unlock()

	go func() {
		defer close(done)
		defer cancel()
		defer t.detach(c)
		if tunFd >= 0 {
			if err := t.AttachTun(tunFd); err != nil {
				say("stopped", err.Error())
				return
			}
		}
		if s != nil {
			if keepStop != nil {
				keepStop()
			}
			if prev != nil {
				<-prev // or it would disconnect the session under this one
			}
			defer func() {
				if s.Unlinked() {
					s.Discard()
				} else {
					s.Close()
				}
			}()
		}
		// forget drops a session WhatsApp no longer knows, so that linking
		// again starts from a clean one.
		forget := func() {
			t.mu.Lock()
			if t.s == s {
				t.s = nil
			}
			t.mu.Unlock()
			s.Discard()
			say("unlinked", "")
		}
		if s != nil && !auto {
			err := c.Login(ctx) // keeps trying: the phone may just have no signal
			switch {
			case errors.Is(err, core.ErrUnlinked):
				forget()
				return
			case ctx.Err() != nil:
				say("stopped", "")
				return
			case err != nil:
				say("stopped", core.NoWhatsApp+err.Error())
				return
			}
		}
		t.mu.Lock()
		port := t.sharePort // SetShare may have changed it while connecting
		t.mu.Unlock()
		if err := t.SetShare(port); err != nil {
			say("stopped", "cannot share the connection: "+err.Error())
			return
		}
		if tunFd < 0 {
			l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", SocksLocalPort))
			if err != nil {
				say("stopped", "cannot offer the SOCKS5 proxy: "+err.Error())
				return
			}
			defer l.Close()
			go c.ServeSOCKSFor(core.UseOtherVPN, ctx, l)
			t.mu.Lock()
			endpoint := t.wireGuard
			t.mu.Unlock()
			if endpoint != "" {
				u, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", WireGuardPort))
				if err != nil {
					say("stopped", "cannot offer the way for WireGuard: "+err.Error())
					return
				}
				defer u.Close()
				go c.ServeUDP(ctx, u, endpoint)
			}
		}
		if auto {
			err = c.RunAuto(ctx, mode == "ask")
		} else {
			err = c.Run(ctx, core.Mode(mode))
		}
		var un *core.UnavailableError
		var no *core.JoinError
		switch {
		case errors.Is(err, core.ErrUnlinked):
			forget()
		case errors.As(err, &no) && no.Why == core.JoinFull:
			say("full", keyLines(no.Keys, "\n"))
		case errors.As(err, &no) && no.Why == core.JoinGone:
			say("gone", "")
		case errors.As(err, &no):
			say("denied", no.Why)
		case errors.Is(err, core.ErrDNSDenied):
			say("denied", "")
		case errors.As(err, &un) && un.NoAnswer:
			say("noserver", un.Reason)
		case errors.As(err, &un) && mode == "auto":
			say("stopped", "no way to the server works on this network: "+un.Reason)
		case errors.As(err, &un):
			files := s != nil && mode != string(core.ModeFiles) && c.FilesAvailable(ctx)
			if ctx.Err() != nil { // the user gave up while that was being found out
				say("stopped", "")
				return
			}
			say("unavailable", fmt.Sprintf("%s|%t|%s", un.Mode, files, un.Reason))
		case err != nil && !errors.Is(err, context.Canceled):
			say("stopped", err.Error())
		default:
			say("stopped", "")
		}
	}()
	return nil
}

// AttachTun gives the running tunnel a VPN interface to carry, replacing the
// one it has, if any; it takes the fd over. With DetachTun it lets the app
// route the phone through the tunnel only while it is on certain networks,
// and keep the tunnel itself connected the whole time.
func (t *Tunnel) AttachTun(tunFd int) error {
	t.mu.Lock()
	c := t.client
	t.mu.Unlock()
	if c == nil {
		_ = os.NewFile(uintptr(tunFd), "tun").Close()
		return errors.New("the tunnel is not running")
	}
	stop, err := c.ServeTUN(tunFd, 1500) // owns tunFd from here
	if err != nil {
		return err
	}
	t.mu.Lock()
	old := t.tunStop
	t.tunStop = stop
	if t.client != c { // stopped or restarted meanwhile: nothing to carry it
		t.tunStop = old
		old = stop
	}
	t.mu.Unlock()
	if old != nil {
		old()
	}
	return nil
}

// DetachTun takes the VPN interface off the tunnel and closes it; the tunnel
// stays connected. The phone's traffic then goes out as if there were no VPN.
func (t *Tunnel) DetachTun() {
	t.mu.Lock()
	stop := t.tunStop
	t.tunStop = nil
	t.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// detach is DetachTun at the end of a run, unless a newer run has taken over.
func (t *Tunnel) detach(c *core.Client) {
	t.mu.Lock()
	mine := t.client == c || t.client == nil
	t.mu.Unlock()
	if mine {
		t.DetachTun()
	}
}

// SetShare turns the proxies for other devices on (port != 0) or off, at once
// if the tunnel is running, and for later starts too: an HTTP proxy on port and
// a SOCKS5 proxy on SocksSharePort, both for private networks only.
func (t *Tunnel) SetShare(port int) error {
	t.mu.Lock()
	t.sharePort = port
	old, c, ctx := t.shareL, t.client, t.ctx
	t.shareL = nil
	t.mu.Unlock()
	for _, l := range old {
		l.Close()
	}
	if port == 0 || c == nil {
		return nil
	}
	hl, err := net.Listen("tcp4", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	sl, err := net.Listen("tcp4", fmt.Sprintf(":%d", SocksSharePort))
	if err != nil {
		hl.Close()
		return err
	}
	hl, sl = hotspotOnly{hl, t.l}, hotspotOnly{sl, t.l}
	t.mu.Lock()
	t.shareL = []net.Listener{hl, sl}
	t.mu.Unlock()
	// Both end with the tunnel, or when their listeners close.
	go c.ServeHTTPProxyFor(core.UseShared, ctx, hl)
	go c.ServeSOCKSFor(core.UseShared, ctx, core.LocalOnly(sl))
	return nil
}

// hotspotOnly refuses connections that arrive over a network the phone itself is on,
// also one that it does not use, such as a Wi-Fi without internet beside mobile data.
// The proxies have no password: they are for devices on the phone's hotspot, not for
// everybody on the same Wi-Fi.
type hotspotOnly struct {
	net.Listener
	phone Listener
}

func (l hotspotOnly) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if at, ok := c.LocalAddr().(*net.TCPAddr); ok && !at.IP.Equal(core.UpstreamIP()) && !l.phone.OnNetwork(at.IP.String()) {
			return c, nil
		}
		c.Close()
	}
}

// NoneLinked in the detail of "noserver" means that the WhatsApp number has no other
// linked device that could be the server.
const NoneLinked = core.NoneLinked

// CheckDNSCode returns an error unless code is a well-formed access code.
func CheckDNSCode(code string) error { return core.CheckDNSCode(code) }

// FindDNSCode returns the access code in a text, such as the whole message that it came
// in, or "" if there is none.
func FindDNSCode(text string) string { return core.FindDNSCode(text) }

// IsOnceCode reports whether code is an access code that works once, which Start exchanges
// for a key.
func IsOnceCode(code string) bool { return core.IsOnceCode(code) }

// SetDevice says what this phone is called in the lists of devices.
func (t *Tunnel) SetDevice(model string) {
	t.mu.Lock()
	t.model = model
	t.mu.Unlock()
}

// SetBefore gives the key or code that was in use before the access code for the next Start,
// "" if none: it is used again if that code works once and is not taken, see "badcode".
func (t *Tunnel) SetBefore(code string) {
	t.mu.Lock()
	t.before = code
	t.mu.Unlock()
}

// SetReplace says which device loses its place to this one at the next Start, if there is
// none free: its id, from "full".
func (t *Tunnel) SetReplace(id string) {
	t.mu.Lock()
	t.replace = id
	t.mu.Unlock()
}

// keyLines are devices that have access, each "<id>|<model>|<added>|<last used>|<1 if it is
// this one>", with the times in seconds. The server keeps the separators out of the model.
func keyLines(keys []core.KeyInfo, sep string) string {
	var list []string
	for _, k := range keys {
		you := 0
		if k.You {
			you = 1
		}
		list = append(list, fmt.Sprintf("%s|%s|%d|%d|%d", k.ID, k.Model, k.Added, k.Used, you))
	}
	return strings.Join(list, sep)
}

// Manage lets an admin see and change who may connect, and anybody their own devices; the
// tunnel must be up. It takes a moment. A name that begins with + is a WhatsApp number, any
// other gets in by an access code. what is
//   - "list", for a line "<name>\t<admin: 1 or 0>\t<down>\t<up>\t<by>\t<devices>\t<phones>\t<code>\t<you>\t<own>\t<keys>\t<old>\t<places>"
//     for each client: the bytes of the last seven days, the admin who added it ("" for
//     the owner), its connections, each "<how> <address or nothing>", with commas between,
//     its WhatsApp numbers, the same way, and as 1 or 0 whether it
//     gets in without WhatsApp, is who asks, and is the server's own WhatsApp account; then
//     its devices, see keyLines, with commas between, 1 if it has a code from before there
//     were keys, and how many devices it may have, 0 for any number;
//   - "me", for the same line about who asks;
//   - "add" or, for one that is there already, "show" or "day": returns "<answer>\t<1 if it
//     was there before>\t<by>\t<seconds>\t0", where the answer is the access code, which
//     works once and for so many seconds, or, for a number, the server's own number, "" if
//     not known;
//   - "move", the same: a code to move this phone's access to another device by;
//   - "remove", "end" (its code from before keys), "number" (with a name and a number), and
//     "drop" (with the id of a device). They are no error if somebody else was faster. The
//     last field is 1 if the dropped device came in by WhatsApp, and so can come back.
//
// An error is a sentence in English, except "denied" (this device is no admin), "old" (the server
// has to be updated) and "down".
func (t *Tunnel) Manage(what, name string) (string, error) {
	t.mu.Lock()
	c := t.client
	t.mu.Unlock()
	if c == nil {
		return "", errors.New("down")
	}
	r, err := c.Manage(what, name)
	t.log.Info().Str("what", what).Str("problem", func() string {
		if err != nil {
			return err.Error()
		}
		return ""
	}()).Msg("clients")
	switch {
	case errors.Is(err, core.ErrDown):
		return "", errors.New("down")
	case errors.Is(err, core.ErrOldServer):
		return "", errors.New("old")
	case r.Denied:
		return "", errors.New("denied")
	case err != nil:
		return "", err
	}
	bit := map[bool]int{true: 1}
	if what != "list" && what != "me" {
		return fmt.Sprintf("%s\t%d\t%s\t%d\t%d", r.Code+r.Server, bit[r.Already], r.By, r.Left, bit[r.Phone]), nil // only one is set
	}
	var b strings.Builder
	for _, p := range r.People {
		var devices []string
		for _, d := range p.Devices {
			how, _, _ := strings.Cut(d.How, ",")
			devices = append(devices, strings.ReplaceAll(how, " ", "-")+" "+d.From)
		}
		fmt.Fprintf(&b, "%s\t%d\t%d\t%d\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%d\t%d\n", p.Name, bit[p.Admin], p.Down, p.Up, p.By, strings.Join(devices, ","), strings.Join(p.Phones, ","), bit[p.Code], bit[p.You], bit[p.Name == r.Server], keyLines(p.Keys, ","), bit[p.Old], p.Places)
	}
	return b.String(), nil
}

// SetResolvers tells the tunnel the DNS servers of the network the phone is
// on, comma separated: DNS mode sends its queries through them. Call it before
// Start and whenever the network changes.
func (t *Tunnel) SetResolvers(servers string) {
	var list []string
	for _, s := range strings.Split(servers, ",") {
		if s = strings.TrimSpace(s); s != "" {
			list = append(list, s)
		}
	}
	t.mu.Lock()
	t.resolvers = list
	c := t.client
	t.mu.Unlock()
	if c != nil {
		c.SetResolvers(list)
	}
}

// SetWireGuard sets the WireGuard server ("host:port") that is reached through
// the tunnel at 127.0.0.1:WireGuardPort while it runs without a VPN interface.
// WireGuard apps cannot use a proxy, so this port stands in for their server.
// Empty means none. It takes effect at the next Start.
func (t *Tunnel) SetWireGuard(endpoint string) {
	t.mu.Lock()
	t.wireGuard = endpoint
	t.mu.Unlock()
}

// DNSLevel says how "https" mode ("direct", "tcp") or "dns" mode ("port53",
// "direct-dns", "resolver", "small") got through (see core.LevelDirect); "" when
// it is not connected.
func (t *Tunnel) DNSLevel() string {
	t.mu.Lock()
	c := t.client
	t.mu.Unlock()
	if c == nil {
		return ""
	}
	return c.DNSLevel()
}

// NetworkChanged tells the running tunnel that the phone moved to another
// network, so it reconnects at once instead of finding the old path dead later.
func (t *Tunnel) NetworkChanged() {
	t.mu.Lock()
	c := t.client
	t.mu.Unlock()
	if c != nil {
		c.NetworkChanged()
	}
}

// SpeedTest measures the running tunnel (about 10 to 20 seconds) and reports the
// result through Listener.OnState("speed", ...). It blocks until done. asked says that the
// user wants it, see core.Client.SpeedTest.
func (t *Tunnel) SpeedTest(asked bool) {
	t.mu.Lock()
	c := t.client
	t.mu.Unlock()
	if c == nil {
		t.l.OnState("speed", "")
		return
	}
	res, err := c.SpeedTest(context.Background(), asked)
	if err != nil {
		t.l.OnState("speed", "")
		return
	}
	t.l.OnState("speed", fmt.Sprintf("%.2f|%.2f|%d", res.DownMbps, res.UpMbps, res.PingMs))
}

// SetCallOnly says whether long downloads over a call go without files beside it. It applies
// from the next Start on.
func (t *Tunnel) SetCallOnly(on bool) {
	t.mu.Lock()
	t.callOnly = on
	t.mu.Unlock()
}

// Stop ends the tunnel in order: it tells the server, hangs up the call, closes
// the VPN interface and disconnects from WhatsApp, and waits for that, which
// takes about a second. On a network too dead even for that it does not wait
// long: it reports the tunnel stopped and leaves the rest to finish alone.
func (t *Tunnel) Stop() {
	t.mu.Lock()
	cancel, done, gone := t.cancel, t.done, t.gone
	t.cancel, t.done, t.gone, t.client, t.shareL = nil, nil, nil, nil, nil
	t.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-time.After(stopGrace):
		gone.Store(true)
		t.l.OnState("stopped", "")
	}
}

// BytesUp and BytesDown are the payload totals of the running tunnel.
func (t *Tunnel) BytesUp() int64 { return t.count(func(c *core.Client) int64 { return c.Up.Load() }) }
func (t *Tunnel) BytesDown() int64 {
	return t.count(func(c *core.Client) int64 { return c.Down.Load() })
}

// UsedByApps and UsedBySites tell what the running tunnel's data went to, the most
// first, one per line: "<uid>\t<bytes down>\t<bytes up>", and for sites "<uid> <site>"
// in place of the uid. Numbers that are no uid: -2 another device, followed by "@" and its
// address if that is known, -3 the other VPN app, -4 name lookups, -5 unknown.
//
// The sites come in the order in which they were last begun to be used, with two more
// numbers, in ms of a clock of their own: when that was, and when they were last used.
func (t *Tunnel) UsedByApps() string {
	return t.used(func(c *core.Client) string {
		apps, _ := c.Used()
		var b strings.Builder
		for _, u := range apps {
			fmt.Fprintf(&b, "%s\t%d\t%d\n", u.User, u.Down, u.Up)
		}
		return b.String()
	})
}

func (t *Tunnel) UsedBySites() string {
	return t.used(func(c *core.Client) string {
		_, sites := c.Used()
		var b strings.Builder
		for _, u := range sites {
			fmt.Fprintf(&b, "%s %s\t%d\t%d\t%d\t%d\n", u.User, u.Site, u.Down, u.Up, u.Began.Milliseconds(), u.Last.Milliseconds())
		}
		return b.String()
	})
}

func (t *Tunnel) used(f func(*core.Client) string) string {
	t.mu.Lock()
	c := t.client
	t.mu.Unlock()
	if c == nil {
		return ""
	}
	return f(c)
}

func (t *Tunnel) count(f func(*core.Client) int64) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client == nil {
		return 0
	}
	return f(t.client)
}
