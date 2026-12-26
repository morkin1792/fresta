package core

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-yamux/v5"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	meowcaller "github.com/purpshell/meowcaller"
)

// Server is a running tunnel server: one list of who may connect and one count
// of what each client used, however clients reach it (WhatsApp, DNS, or both).
type Server struct{ adm *admin }

// NewServer starts a server on the configuration at configPath. It serves
// nothing until ServeWhatsApp or ServeDNS is called.
func NewServer(ctx context.Context, configPath string) (*Server, error) {
	cfg, err := LoadServerConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", configPath, err)
	}
	adm := newAdmin(nil, configPath, cfg)
	go adm.run(ctx)
	return &Server{adm}, nil
}

// Close saves what the server counted; call it before the process exits.
func (sv *Server) Close() { sv.adm.saveUsage() }

// ServeWhatsApp serves clients that reach the server through the WhatsApp
// account s is linked to, over calls and over the message link, until ctx ends
// or the link is removed. Clients on the account itself are always served;
// other numbers if the configuration lists them (the message link only ever
// accepts the account itself). Call it at most once.
func (sv *Server) ServeWhatsApp(ctx context.Context, s *Session) error {
	adm := sv.adm
	adm.s, adm.upload = s, s.uploadFile
	adm.setOwn(s.Phone())
	go adm.dropOwn(ctx, s)
	k := &knocks{armed: map[string]time.Time{}}
	s.knocks.Store(k)
	s.adm.Store(adm)
	gate := func(o meowcaller.IncomingOffer) bool { return s.admits(k, o) }
	s.offerGate.Store(&gate)
	defer s.offerGate.Store(nil)
	defer s.adm.Store(nil)

	s.calls.OnIncomingCall(func(call *meowcaller.Call) {
		peer := call.Peer()
		key := peer.String()
		s.linkMu.Lock()
		link := s.links[key]
		resumed := link != nil && !link.closed()
		var old *meowcaller.Call
		if resumed {
			old = link.attach(call)
		} else {
			link = newCallConn(call)
			s.links[key] = link
		}
		s.linkMu.Unlock()
		if old != nil {
			_ = old.Hangup()
		}
		if !resumed {
			go s.serveCallLink(ctx, adm, peer, link)
		}
		if err := call.Answer(); err != nil {
			s.log.Error().Err(err).Str("peer", key).Msg("answer failed")
		}
	})

	s.msgMu.Lock()
	s.msgAccept = func(c *msgConn) {
		y, err := yamux.Server(c, msgYamuxConf(c.files), nil)
		if err != nil {
			c.Close()
			return
		}
		s.log.Info().Str("peer", c.peer.String()).Bool("files", c.files).Msg("client connected over messages")
		how := "text mode"
		if c.files {
			how = "files mode"
		}
		serveMux(yamuxMux{y: y}, adm, visitor{who: "+" + s.Phone(), how: how, phone: s.Phone()}, always(rankOwner)) // the message link is for the own account only
		s.log.Info().Str("peer", c.peer.String()).Msg("client disconnected")
	}
	s.msgMu.Unlock()

	kctx, stop := context.WithCancel(ctx)
	defer stop()
	go s.keepConnected(kctx)
	s.log.Info().Msg("server ready")
	select {
	case <-ctx.Done():
	case <-s.unlinked:
		adm.saveUsage()
		return ErrUnlinked
	}
	adm.saveUsage() // before returning: the process exits right after
	// Say so to the clients over messages, who would take two minutes to notice.
	s.msgMu.Lock()
	conns := slices.Collect(maps.Values(s.msgConns))
	s.msgMu.Unlock()
	var bye sync.WaitGroup
	for _, c := range conns {
		bye.Go(func() { _ = c.Close() })
	}
	bye.Wait()
	return ctx.Err()
}

// admits reports whether a call is a tunnel client's. Only From is WhatsApp's
// word for who is calling. Creator, by which the call is known from here on, is
// written by the caller, who could put the owner's own number there: it counts
// only if it names the same account.
func (s *Session) admits(k *knocks, o meowcaller.IncomingOffer) bool {
	return !o.Group && o.From.User != "" &&
		(o.Creator.User == o.From.User || s.phoneOf(o.Creator) == s.phoneOf(o.From)) &&
		(s.ownAccount(o.From) || k.admitted(o.From.User))
}

// serveCallLink serves one client's call link for as long as it has a live
// stream session. The session outlives a dropped call: the client redials and
// the link moves onto the new call. A client that restarted opens a new session
// on the same link, which replaces the old one. A client that vanished is
// noticed by the session's idle timeout.
func (s *Session) serveCallLink(ctx context.Context, adm *admin, peer types.JID, link *callConn) {
	key := peer.String()
	defer func() {
		// Closed under the lock: from here on a new call from this client gets a
		// link of its own instead of being attached to this one and hung up.
		s.linkMu.Lock()
		if s.links[key] == link {
			delete(s.links, key)
		}
		link.Close()
		s.linkMu.Unlock()
		_ = link.call.Load().Hangup()
	}()
	ln, err := listenQUIC(link)
	if err != nil {
		s.log.Error().Err(err).Str("peer", key).Msg("cannot serve the call link")
		return
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sessions := make(chan mux)
	go func() {
		for {
			m, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			select {
			case sessions <- m:
			case <-ctx.Done():
				m.Close()
				return
			}
		}
	}()

	var cur mux
	var curDone <-chan struct{}
	setup := time.After(callSetupTimeout)
	// What this number may do. Asked again all the time: it can be changed at the
	// server's own terminal, by another process.
	var may atomic.Int32
	name := "+" + s.Phone()
	still := func() bool {
		r, ok := rankOwner, true
		if !s.ownAccount(peer) {
			name, r, ok = adm.numberOf(peer.User, s.phoneOf(peer))
		}
		may.Store(int32(r))
		return ok
	}
	again := time.NewTicker(5 * time.Second)
	defer again.Stop()
	for {
		select {
		case m := <-sessions:
			// Asked again here: the number may have been removed since its knock
			// let the call in.
			if !still() {
				s.log.Info().Str("peer", key).Msg("refused: no longer allowed")
				m.Close()
				return
			}
			if cur != nil {
				cur.Close()
			}
			cur, curDone, setup = m, m.Done(), nil
			go link.logStats(ctx, s.log, m)
			go serveMux(m, adm, visitor{who: name, how: howCall, phone: s.vouched(peer), limited: !s.ownAccount(peer)}, func() rank { return rank(may.Load()) })
			s.log.Info().Str("peer", key).Msg("client connected over a call")
		case <-link.moved:
			// The client has placed a new call, to resume its session or to open
			// a new one, and gets the full time for that. Until it is up the end
			// of the old session does not end the link: that would hang up the
			// call the client has just placed.
			setup = time.After(callSetupTimeout)
		case <-again.C:
			if s.online() && !still() { // offline, WhatsApp cannot say whose number it is
				s.log.Info().Str("peer", key).Msg("disconnected: no longer allowed")
				if cur != nil {
					cur.Close()
				}
				return
			}
		case <-curDone:
			s.log.Info().Str("peer", key).Msg("client disconnected")
			cur, curDone = nil, nil
			if setup == nil && len(link.moved) == 0 {
				return
			}
		case <-setup:
			setup = nil
			if cur != nil {
				continue // resumed
			}
			s.log.Warn().Str("peer", key).Msg("client never opened the tunnel")
			return
		case <-ctx.Done():
			return
		}
	}
}

// serveMux serves a client's flows until its session ends. With adm set, the
// client shows in the status report and its traffic is counted. may is asked for
// each flow: an access code can become an admin's, or stop being one, at any time.
func serveMux(m mux, adm *admin, who visitor, may func() rank) {
	defer m.Close()
	var cs *clientSession
	if adm != nil {
		var leave func()
		cs, leave = adm.enter(who, func() { m.Close() })
		defer leave()
	}
	for {
		st, err := m.Accept()
		if err != nil {
			return
		}
		if adm != nil {
			st = &metered{Conn: st, a: adm, cs: cs}
		}
		go serveStream(st, adm, cs, may)
	}
}

const howCall = "video call"

func always(r rank) func() rank { return func() rank { return r } }

// A client on another WhatsApp number announces itself with a "knock": a chat
// message sent just before it calls. Only then, and only for a number the owner
// has allowed, does the server answer that number's next call. Without a knock
// a call is somebody really calling this number, and the server must not touch
// it. WhatsApp itself vouches for who sent the message, so the knock carries no
// secret, only the time it was sent.
const (
	knockPrefix = "fresta-knock:"
	knockWindow = 2 * time.Minute  // clock difference tolerated in a knock
	knockArmed  = 45 * time.Second // how long a knock admits the number's calls
)

// knockText is the message a client sends.
func knockText(now time.Time) string {
	return knockPrefix + strconv.FormatInt(now.Unix(), 10)
}

// knockFresh reports whether a knock was sent just now, not replayed from an
// old chat. (Builds that had a password put more after the time; it is ignored.)
func knockFresh(text string, now time.Time) bool {
	t, _, _ := strings.Cut(strings.TrimPrefix(text, knockPrefix), ":")
	sent, err := strconv.ParseInt(t, 10, 64)
	return err == nil && now.Sub(time.Unix(sent, 0)).Abs() <= knockWindow
}

// knocks tracks which other numbers have just knocked.
type knocks struct {
	mu    sync.Mutex
	armed map[string]time.Time // user -> admitted until
}

// admit lets calls from the given identities in for a short while (a sender is
// known by a phone-number id and a LID).
func (k *knocks) admit(now time.Time, users ...string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for u, until := range k.armed { // forget the expired, so the table stays small
		if now.After(until) {
			delete(k.armed, u)
		}
	}
	for _, u := range users {
		if u != "" {
			k.armed[u] = now.Add(knockArmed)
		}
	}
}

func (k *knocks) admitted(user string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return time.Now().Before(k.armed[user])
}

// onChat handles a chat message arriving at a server: a client's knock, or a
// management command.
func (s *Session) onChat(m *events.Message) {
	adm, k := s.adm.Load(), s.knocks.Load()
	if adm == nil || k == nil {
		return
	}
	text := m.Message.GetConversation()
	if text == "" {
		text = m.Message.GetExtendedTextMessage().GetText()
	}
	if !strings.HasPrefix(text, knockPrefix) {
		adm.onChat(m, text)
		return
	}
	if m.Info.IsFromMe || m.Info.IsGroup {
		return
	}
	now := time.Now()
	_, _, ok := adm.numberOf(senderIDs(s, m)...)
	ok = ok && knockFresh(text, now)
	if ok {
		k.admit(now, m.Info.Sender.User, m.Info.SenderAlt.User)
	}
	s.log.Info().Str("from", s.phoneOf(m.Info.Sender)).Bool("admitted", ok).Msg("knock from another number")
}
