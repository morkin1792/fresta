package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	mrand "math/rand/v2"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"github.com/polymorfa/hypermeow/types"
	"github.com/purpshell/meowcaller"
	"github.com/rs/zerolog"
	"github.com/sagernet/quic-go"
	"golang.org/x/net/dns/dnsmessage"

	"fresta/dnstt/dns"
	"fresta/dnstt/turbotunnel"
)

// emuLink is one direction pair of an emulated call link: sends block at a
// byte rate (as the relay hop does), then each datagram is lost with probability
// loss or delivered after delay.
type emuLink struct {
	*inbox
	peer *emuLink
	rate float64 // bytes per second
	loss float64
	wait time.Duration
	mu   sync.Mutex
	next time.Time
}

func emuPair(mbps, loss float64, delay time.Duration) (a, b *emuLink) {
	a = &emuLink{inbox: newInbox(), rate: mbps * 1e6 / 8, loss: loss, wait: delay}
	b = &emuLink{inbox: newInbox(), rate: mbps * 1e6 / 8, loss: loss, wait: delay}
	a.peer, b.peer = b, a
	return a, b
}

func (p *emuLink) WriteTo(b []byte, _ net.Addr) (int, error) {
	if len(b) > linkMTU {
		panic("datagram above link MTU")
	}
	p.mu.Lock()
	now := time.Now()
	if p.next.Before(now) {
		p.next = now
	}
	p.next = p.next.Add(time.Duration(float64(len(b)) / p.rate * float64(time.Second)))
	sleep := p.next.Sub(now)
	p.mu.Unlock()
	if sleep > 5*time.Millisecond {
		time.Sleep(sleep)
	}
	if mrand.Float64() >= p.loss {
		d := bytes.Clone(b)
		time.AfterFunc(p.wait, func() { p.peer.push(d) })
	}
	return len(b), nil
}

// emuMux brings up the tunnel's stream layer over an emulated link.
func emuMux(t *testing.T, mbps, loss float64, delay time.Duration) (client, server mux) {
	t.Helper()
	a, b := emuPair(mbps, loss, delay)
	t.Cleanup(func() { a.Close(); b.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv := make(chan mux, 1)
	go func() {
		ln, err := listenQUIC(b)
		if err != nil {
			t.Error(err)
			srv <- nil
			return
		}
		t.Cleanup(func() { ln.Close() })
		m, err := ln.Accept(ctx)
		if err != nil {
			t.Error(err)
		}
		srv <- m
	}()
	client, err := dialQUIC(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	server = <-srv
	t.Cleanup(func() { client.Close(); server.Close() })
	return client, server
}

// A megabyte must cross a link that loses 3% of its datagrams, through the same
// stream layer and header the tunnel uses, and a half-close must still let the
// reply through.
func TestMuxOverLossyLink(t *testing.T) {
	cm, sm := emuMux(t, 20, 0.03, 20*time.Millisecond)
	want := make([]byte, 1<<20)
	rand.Read(want)
	go func() { // server: echo the whole request back after the client half-closes
		st, err := sm.Accept()
		if err != nil {
			return
		}
		defer st.Close()
		if kind, addr, err := readHeader(st); err != nil || kind != kindTCP || addr != "example.com:443" {
			return
		}
		got, _ := io.ReadAll(st)
		st.Write(got)
		closeWrite(st)
		time.Sleep(time.Second) // let the reply drain before the full close
	}()

	st, err := cm.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeHeader(st, kindTCP, "example.com:443"); err != nil {
		t.Fatal(err)
	}
	go func() { st.Write(want); closeWrite(st) }()
	st.SetReadDeadline(time.Now().Add(30 * time.Second))
	got, err := io.ReadAll(st)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("echo mismatch: %d bytes, err %v", len(got), err)
	}
}

// TestLinkThroughput reports goodput over emulated links; it documents what the
// stream layer costs on top of the raw link rate. Run with -v.
func TestLinkThroughput(t *testing.T) {
	if testing.Short() {
		t.Skip("benchmark")
	}
	for _, c := range []struct {
		mbps, loss float64
		delay      time.Duration
	}{{5, 0, 30 * time.Millisecond}, {5, 0.01, 30 * time.Millisecond}, {5, 0, 250 * time.Millisecond}, {5, 0.01, 250 * time.Millisecond}, {20, 0.005, 60 * time.Millisecond}} {
		cm, sm := emuMux(t, c.mbps, c.loss, c.delay)
		const size = 6 << 20
		go func() {
			st, err := sm.Accept()
			if err != nil {
				return
			}
			io.Copy(io.Discard, st)
			st.Write([]byte{1})
			closeWrite(st)
			time.Sleep(time.Second)
		}()
		st, _ := cm.Open()
		start := time.Now()
		st.Write(make([]byte, size))
		closeWrite(st)
		io.ReadAll(st)
		el := time.Since(start)
		t.Logf("link %4.1f Mbps, loss %4.1f%%, delay %3dms: goodput %.2f Mbps (%.0f%% of link)",
			c.mbps, c.loss*100, c.delay.Milliseconds(), size*8/1e6/el.Seconds(), size*8/1e6/el.Seconds()/c.mbps*100)
	}
}

func TestPublicDest(t *testing.T) {
	for addr, want := range map[string]bool{
		"1.1.1.1": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.0.0.5": false, "192.168.1.1": false, "172.16.0.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "::1": false, "fe80::1": false,
		"fd00::1": false, "::ffff:127.0.0.1": false, "0.0.0.0": false, "224.0.0.1": false,
		"0.1.2.3": false, "168.63.129.16": false, "64:ff9b::a00:1": false, "64:ff9b:1::a00:1": false,
		"::7f00:1": false, "2002:7f00:1::": false, "2001::1": false, "fec0::1": false, "2001:4860:4860::8888": true,
	} {
		if got := publicDest(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicDest(%s) = %v, want %v", addr, got, want)
		}
	}
	// A zone, which Linux ignores here, does not get a refused address past the check.
	if err := outbound(rankGuest).Control("tcp6", "[64:ff9b::a00:1%eth0]:22", nil); err == nil {
		t.Error("a zone hid the address")
	}
	// Nobody reaches the server's loopback, not even its owner.
	for _, who := range []rank{rankGuest, rankAdmin, rankOwner} {
		if _, err := outbound(who).Dial("tcp", "127.0.0.1:1"); err == nil {
			t.Error("dial to loopback was allowed")
		}
	}
}

func TestUnframeAndSOCKS(t *testing.T) {
	if p, ok := unframe([]byte{0, 0, 0, 1, nalIDR, 0, 0, 1, 9}); !ok || !bytes.Equal(p, []byte{0, 0, 1, 9}) {
		t.Fatal("unframe")
	}
	if _, ok := unframe([]byte{0, 0, 0, 1, 0x41, 1}); ok {
		t.Fatal("unframed a non-tunnel NAL")
	}
	var rw bytes.Buffer
	rw.Write([]byte{5, 1, 0})                                  // greeting
	rw.Write(append([]byte{5, 1, 0, 3, 11}, "example.com"...)) // CONNECT example.com
	rw.Write([]byte{0x01, 0xbb})                               // :443
	if addr, err := socksHandshake(&rw); err != nil || addr != "example.com:443" {
		t.Fatalf("socks: %q %v", addr, err)
	}
}

// A megabyte each way must cross a message link that loses 10% of its frames
// (WhatsApp sometimes fails to decrypt one) and delivers some out of order.
func TestMsgConnSurvivesLoss(t *testing.T) {
	msgAckDelay, msgGapWait, msgResend = 5*time.Millisecond, 20*time.Millisecond, 150*time.Millisecond
	a, b := &msgConn{}, &msgConn{}
	wire := func(to *msgConn) func(context.Context, string, *waE2E.DocumentMessage) error {
		return func(_ context.Context, field string, doc *waE2E.DocumentMessage) error {
			if mrand.Float64() < 0.10 {
				return nil // lost on the way
			}
			seq, ack, _ := strings.Cut(field, ":")
			go func() {
				time.Sleep(time.Duration(mrand.IntN(3)) * time.Millisecond) // reorders
				to.onFrame(seq, ack, doc)
			}()
			return nil
		}
	}
	a.send, b.send = wire(b), wire(a)
	a.start()
	b.start()
	defer a.fail(net.ErrClosed)
	defer b.fail(net.ErrClosed)

	want := make([]byte, 1<<20)
	rand.Read(want)
	for _, dir := range [][2]*msgConn{{a, b}, {b, a}} {
		go dir[0].Write(want)
		got := make([]byte, len(want))
		done := make(chan error, 1)
		go func() { _, err := io.ReadFull(dir[1], got); done <- err }()
		select {
		case err := <-done:
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("stream corrupted: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("stream stalled")
		}
	}
}

// A knock admits a number's calls for a while, if it is fresh; an old one
// (replayed from a chat) does not count, and nobody is admitted without one.
func TestKnock(t *testing.T) {
	now := time.Now()
	if !knockFresh(knockText(now), now) || !knockFresh(knockText(now)+":anything-an-older-build-added", now) {
		t.Fatal("fresh knock refused")
	}
	if knockFresh(knockText(now.Add(-time.Hour)), now) || knockFresh(knockPrefix+"junk", now) {
		t.Fatal("stale or malformed knock accepted")
	}
	k := &knocks{armed: map[string]time.Time{}}
	k.admit(now, "alice", "alice-lid", "")
	if !k.admitted("alice") || !k.admitted("alice-lid") || k.admitted("bob") || k.admitted("") {
		t.Fatal("wrong numbers admitted")
	}
	// A sender is known by several names; any of them being listed is enough.
	a := &admin{cfg: &ServerConfig{Allowed: []string{"5511"}, Admins: []string{"5533"}}}
	for _, c := range []struct {
		ids  []string
		name string
		may  rank
	}{{[]string{"5511"}, "+5511", rankGuest}, {[]string{"some-lid", "5511"}, "+5511", rankGuest}, {[]string{"5522", "other-lid"}, "", rankGuest}, {nil, "", rankGuest}, {[]string{"some-lid", "5533"}, "+5533", rankAdmin}} {
		if name, may, ok := a.numberOf(c.ids...); name != c.name || may != c.may || ok != (c.name != "") {
			t.Errorf("%v: %q, %v, %v", c.ids, name, may, ok)
		}
	}
	if a.is("", "") || a.is("", "5511") {
		t.Fatal("no number, yet somebody is it")
	}
}

// Who a call is from is WhatsApp's word, never the caller's: an offer that
// claims to be the owner's, or an allowed number's, does not get in.
func TestCallIdentity(t *testing.T) {
	s, err := Open(t.Context(), t.TempDir()+"/s.db", zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	jid := func(user string, dev uint16, lid bool) types.JID {
		if lid {
			return types.JID{User: user, Device: dev, Server: types.HiddenUserServer}
		}
		return types.JID{User: user, Device: dev, Server: types.DefaultUserServer}
	}
	id := jid("5511", 1, false)
	s.wa.Store.ID, s.wa.Store.LID = &id, jid("900", 1, true)
	s.wa.Store.LIDs = s.db.LIDMap // set by linking
	for lid, pn := range map[string]string{"900": "5511", "901": "5522", "666": "6666"} {
		if err := s.wa.Store.LIDs.PutLIDMapping(t.Context(), jid(lid, 0, true), jid(pn, 0, false)); err != nil {
			t.Fatal(err)
		}
	}
	k := &knocks{armed: map[string]time.Time{}}
	k.admit(time.Now(), "5522", "901")
	for _, c := range []struct {
		what          string
		from, creator types.JID
		group, want   bool
	}{
		{"own device", jid("900", 4, true), jid("900", 4, true), false, true},
		{"own device, by number", jid("5511", 4, false), jid("900", 4, true), false, true},
		{"allowed number that knocked", jid("901", 0, true), jid("901", 0, true), false, true},
		{"the same, by number", jid("5522", 0, false), jid("901", 0, true), false, true},
		{"stranger", jid("666", 0, true), jid("666", 0, true), false, false},
		{"stranger posing as the owner", jid("666", 0, true), jid("900", 0, true), false, false},
		{"the same, by number", jid("6666", 0, false), jid("5511", 0, false), false, false},
		{"stranger posing as an allowed number", jid("666", 0, true), jid("901", 0, true), false, false},
		{"allowed number posing as the owner", jid("901", 0, true), jid("900", 0, true), false, false},
		{"no sender", types.JID{}, jid("900", 0, true), false, false},
		{"group call", jid("900", 4, true), jid("900", 4, true), true, false},
	} {
		if got := s.admits(k, meowcaller.IncomingOffer{From: c.from, Creator: c.creator, Group: c.group}); got != c.want {
			t.Errorf("%s: admitted %v, want %v", c.what, got, c.want)
		}
	}
}

// Management commands change who may connect, and only the owner touches the admins.
func TestAdminCommands(t *testing.T) {
	cfg := &ServerConfig{}
	if err := cfg.SetupDNS("t.example.com", "203.0.113.7"); err != nil {
		t.Fatal(err)
	}
	a := &admin{path: t.TempDir() + "/server.json", cfg: cfg, sessions: map[*clientSession]struct{}{}, usage: map[string]map[int64][2]int64{}, totals: map[string][2]int64{}, start: time.Now(), s: nil}
	for _, c := range []struct {
		cmd  string
		who  rank
		want string
	}{
		{"/add", rankAdmin, "say who"},
		{"/add +55 11 99999-8888", rankAdmin, "With WhatsApp"},
		{"/clients", rankAdmin, "+5511999998888"},
		{"/clients", rankAdmin, "+5511999998888, added by ana"},
		{"/admin +5511777776666", rankOwner, "not a client"},
		{"/add +5511777776666", rankOwner, "With WhatsApp"},
		{"/admin +5511777776666", rankAdmin, "only the server's owner"},
		{"/admin +5511777776666", rankOwner, "is now an admin"},
		{"/remove +5511777776666", rankAdmin, "is an admin"},
		{"/admin", rankAdmin, "+5511777776666 (admin)"},
		{"/admin +5511777776666 off", rankOwner, "no longer an admin"},
		{"/admin +5511777776666 off", rankOwner, "no longer an admin"},
		{"/remove +5511777776666", rankAdmin, "removed"},
		{"/admin +5511777776666", rankOwner, "not a client"}, // somebody else was faster
		{"/add +5511777776666", rankOwner, "With WhatsApp"},
		{"/admin +5511777776666", rankOwner, "is now an admin"},
		{"/remove +5511999998888", rankAdmin, "removed"},
		{"/remove +5511999998888", rankAdmin, "not a client"},
		{"/add maria", rankAdmin, "t.example.com/"},
		{"/add maria", rankAdmin, "a client already"},
		{"/add maria silva", rankAdmin, "one short word"},
		{"/code maria", rankAdmin, "within 5 minutes"},
		{"/code maria 24h", rankAdmin, "within 24 hours"},
		{"/code", rankAdmin, "say who"},
		{"/number maria", rankAdmin, "and the number"},
		{"/number maria +55 11 88888-7777", rankAdmin, "up to 3 devices"},
		{"/clients", rankAdmin, "maria, +5511888887777"},
		{"/remove +5511888887777", rankAdmin, "removed"},
		{"/add +5511", rankAdmin, "whole WhatsApp number"},
		{"/add Maria", rankAdmin, "a client already"},
		{"/admin maria", rankAdmin, "only the server's owner"},
		{"/admin joao", rankOwner, "not a client"},
		{"/admin maria", rankOwner, "is now an admin"},
		{"/clients", rankAdmin, "maria (admin)"},
		{"/add maria", rankAdmin, "is an admin"}, // that code would make them one too
		{"/remove maria", rankAdmin, "is an admin"},
		{"/remove maria", rankOwner, "removed"},
		{"/add maria", rankAdmin, "t.example.com/"}, // and is somebody else, no admin
		{"/remove maria", rankAdmin, "removed"},
		{"/remove", rankOwner, "say who"},
		{"/usage", rankAdmin, "no data used"},
		{"/HELP", rankAdmin, "/status"},
	} {
		if got := a.command(strings.Fields(c.cmd), caller{rank: c.who, name: "ana"}); !strings.Contains(got, c.want) {
			t.Errorf("%q answered %q, want it to mention %q", c.cmd, got, c.want)
		}
	}
	// Removing a number ends the connection it has open, and nobody else's.
	kicked := make(chan string, 2)
	a.enter(visitor{who: "+5511999998888"}, func() { kicked <- "removed" })
	a.enter(visitor{who: "+55119999988880"}, func() { kicked <- "other" })
	a.command(strings.Fields("/add +5511999998888"), caller{rank: rankOwner})
	a.command(strings.Fields("/remove +5511999998888"), caller{rank: rankOwner})
	select {
	case who := <-kicked:
		if who != "removed" {
			t.Fatal("disconnected the wrong client")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a removed number stayed connected")
	}
	// Ordinary chat, even when it starts with a slash, is not a command.
	for _, text := range []string{"/home/me/notes.txt", "/statusx", "/", "/password 1234"} {
		if got := a.command(strings.Fields(text), caller{rank: rankOwner}); got != "" {
			t.Errorf("%q was answered: %q", text, got)
		}
	}
	saved, err := LoadServerConfig(a.path)
	if err != nil || len(saved.Allowed) != 0 || !slices.Equal(saved.Admins, []string{"5511777776666"}) {
		t.Fatalf("saved configuration is wrong: %+v, %v", saved, err)
	}
	// The message with a code can be pasted whole, and the one admin number that
	// versions before 0.1.22 had stays one.
	if code := FindDNSCode(replyQuote + a.command([]string{"/add", "rui"}, caller{rank: rankOwner}) + replyQuote); code == "" || code != a.manage("show", "rui", caller{rank: rankOwner}).Code || !IsOnceCode(code) {
		t.Error("the code is not found in the message that brings it")
	}
	if err := os.WriteFile(a.path, []byte(`{"manager":"5511"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := Manage(a.path, "add", "maria"); err == nil || r.Code != "" {
		t.Error("a server without access codes gave one")
	}
	if old, err := LoadServerConfig(a.path); err != nil || !slices.Equal(old.Admins, []string{"5511"}) || old.Manager != "" {
		t.Errorf("an old configuration was read as %+v, %v", old, err)
	}
	a.count(&clientSession{visitor: visitor{who: "+5511"}}, 3<<20, 1<<20)
	if got := a.command([]string{"/usage"}, caller{rank: rankAdmin}); !strings.Contains(got, "3.0 MB down, 1.0 MB up") {
		t.Errorf("usage report: %q", got)
	}
}

// A server from before Manage closes the stream without a word, as one without an
// admin does here; the user is told to update it.
func TestManageOldServer(t *testing.T) {
	quicClient, quicServer := emuMux(t, 50, 0, 5*time.Millisecond)
	a, b := net.Pipe()
	yc, err := yamux.Client(a, msgYamuxConf(false), nil)
	if err != nil {
		t.Fatal(err)
	}
	ys, err := yamux.Server(b, msgYamuxConf(false), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range [][2]mux{{quicClient, quicServer}, {yamuxMux{y: yc}, yamuxMux{y: ys}}} {
		go serveMux(m[1], nil, visitor{}, always(rankGuest))
		c := &Client{}
		c.setMux(m[0], nil)
		if _, err := c.Manage("list", ""); !errors.Is(err, ErrOldServer) {
			t.Errorf("over %T: %v", m[0], err)
		}
		m[0].Close()
		if _, err := c.Manage("list", ""); err == nil || errors.Is(err, ErrOldServer) {
			t.Errorf("over %T, closed: %v", m[0], err)
		}
	}
}

// Admins act at the same time, from the server's terminal too, which is another process,
// and on lists that are old by then.
func TestAdminsAtOnce(t *testing.T) {
	path := t.TempDir() + "/server.json"
	if err := EditServerConfig(path, func(c *ServerConfig) error { return c.SetupDNS("", "203.0.113.7") }); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadServerConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	server := newAdmin(nil, path, cfg)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			if r := server.manage("add", fmt.Sprintf("a%d", i), caller{rank: rankAdmin, name: "ana"}); r.Error != "" {
				t.Error(r.Error)
			}
		})
		wg.Go(func() {
			if _, err := Manage(path, "add", fmt.Sprintf("b%d", i)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	list, err := Manage(path, "list", "")
	if err != nil || len(list.People) != 80 || list.People[0].By != "ana" || list.People[79].By != "" {
		t.Fatalf("%d clients of 80 are there, %v", len(list.People), err)
	}
	// a0 is on ana's screen while the owner removes it.
	if r, err := Manage(path, "remove", "a0"); err != nil || r.Already {
		t.Fatal(r, err)
	}
	ana := caller{rank: rankAdmin, name: "ana"}
	if r := server.manage("remove", "a0", ana); r.Error != "" || !r.Already {
		t.Errorf("removed twice: %+v", r)
	}
	if r := server.manage("show", "a0", ana); r.Error == "" || r.Code != "" {
		t.Errorf("looking at a client that is gone brought it back: %+v", r)
	}
	first := server.manage("add", "a0", caller{rank: rankAdmin, name: "rui"})
	if again := server.manage("add", "a0", ana); !again.Already || again.By != "rui" || again.Code != first.Code || first.Already {
		t.Errorf("added twice: %+v, then %+v", first, again)
	}
}

// The speed test must report roughly the rate of the link it runs over.
func TestSpeedTest(t *testing.T) {
	if testing.Short() {
		t.Skip("takes ten seconds")
	}
	cm, sm := emuMux(t, 8, 0, 20*time.Millisecond)
	go serveMux(sm, nil, visitor{}, always(rankGuest))
	c := &Client{}
	c.mode.Store(ModeCall)
	c.setMux(cm, nil)
	res, err := c.SpeedTest(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("8 Mbps link, 40 ms round trip: measured down %.1f, up %.1f Mbps, delay %d ms", res.DownMbps, res.UpMbps, res.PingMs)
	if res.DownMbps < 4 || res.DownMbps > 9 || res.UpMbps < 4 || res.UpMbps > 9 || res.PingMs < 35 || res.PingMs > 200 {
		t.Fatalf("implausible result: %+v", res)
	}
}

// What another VPN app sends to the local port reaches its server through the
// tunnel, each sender gets its own answers, and a flow that ends is replaced.
func TestServeUDP(t *testing.T) {
	cm, sm := emuMux(t, 50, 0, 5*time.Millisecond)
	go func() { // server: echo two datagrams of each flow, then end it
		for {
			st, err := sm.Accept()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				kind, addr, err := readHeader(st)
				if err != nil || kind != kindUDP || addr != "vpn.example.com:51820" {
					t.Errorf("header: %c %q %v", kind, addr, err)
					return
				}
				u := &udpStream{Conn: st}
				buf := make([]byte, 2000)
				for range 2 {
					if n, err := u.Read(buf); err == nil {
						_, _ = u.Write(buf[:n])
					}
				}
				closeWrite(st)
			}()
		}
	}()
	c := NewClient(nil, "")
	l, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.ServeUDP(ctx, l, "vpn.example.com:51820") }()
	buf := make([]byte, 2000)
	ask := func(u net.Conn, wait time.Duration) bool {
		want := make([]byte, 1400)
		rand.Read(want)
		_, _ = u.Write(want)
		_ = u.SetReadDeadline(time.Now().Add(wait))
		n, err := u.Read(buf)
		return err == nil && bytes.Equal(buf[:n], want)
	}
	one, _ := net.Dial("udp4", l.LocalAddr().String())
	two, _ := net.Dial("udp4", l.LocalAddr().String())
	defer one.Close()
	defer two.Close()
	if ask(one, 100*time.Millisecond) {
		t.Fatal("an answer with no tunnel up")
	}
	c.setMux(cm, nil)
	for i := range 3 {
		if !ask(one, 2*time.Second) || !ask(two, 2*time.Second) {
			t.Fatalf("round %d: no answer, or somebody else's", i)
		}
		time.Sleep(50 * time.Millisecond) // the end of a flow travels too
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("still serving after the end")
	}
}

// The gateway is asked for names when the configured DNS servers are out of
// reach, so it must be read right from the kernel's table.
func TestGateways(t *testing.T) {
	routes := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\n" +
		"wlan0\t00000000\t648B1C0A\t0003\t0\t0\t600\t00000000\n" +
		"wlan0\t008B1C0A\t00000000\t0001\t0\t0\t600\t00FFFFFF\n" +
		"tun0\t00000000\t00000000\t0001\t0\t0\t50\t00000000\n"
	if got := parseGateways(routes); len(got) != 1 || got[0] != "10.28.139.100" {
		t.Fatalf("gateways = %v", got)
	}
	// A resolver that fails must not hide one that answers.
	dead := &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("unreachable")
	}}
	ips, err := firstAnswer(context.Background(), []*net.Resolver{dead, net.DefaultResolver}, "localhost")
	if err != nil || len(ips) == 0 {
		t.Fatalf("lookup: %v %v", ips, err)
	}
}

// Reconnecting must slow down when it keeps failing, and never stop.
func TestRetryDelay(t *testing.T) {
	if retryDelay(0) != 2*time.Second || retryDelay(1) != 2*time.Second {
		t.Fatal("the first retries must be quick")
	}
	for i := 1; i < 50; i++ {
		if retryDelay(i) < retryDelay(i-1) || retryDelay(i) > 5*time.Minute {
			t.Fatalf("delay after %d failures: %v", i, retryDelay(i))
		}
	}
	if retryDelay(49) != 5*time.Minute {
		t.Fatal("the delay must settle at five minutes")
	}
}

// In VPN mode a question for an IPv6 address is answered "none" on the spot;
// everything else must go through untouched.
func TestNoIPv6(t *testing.T) {
	query := func(qtype byte, extra ...byte) []byte {
		q := []byte{0xab, 0xcd, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, byte(len(extra) / 11)}
		q = append(q, 6, 'g', 'o', 'o', 'g', 'l', 'e', 3, 'c', 'o', 'm', 0, 0, qtype, 0, 1)
		return append(q, extra...)
	}
	opt := []byte{0, 0, 41, 0x10, 0, 0, 0, 0, 0, 0, 0} // EDNS, as real resolvers send
	for _, q := range [][]byte{query(28), query(28, opt...)} {
		r := noIPv6(q)
		if r == nil || r[0] != 0xab || r[1] != 0xcd || r[2] != 0x81 || r[3] != 0x80 || len(r) != 28 ||
			!bytes.Equal(r[4:12], []byte{0, 1, 0, 0, 0, 0, 0, 0}) || !bytes.Equal(r[12:], q[12:28]) {
			t.Fatalf("answer to an AAAA query: %x", r)
		}
	}
	for name, q := range map[string][]byte{
		"an A query": query(1), "a response": append([]byte{0, 0, 0x81, 0x80}, query(28)[4:]...),
		"truncated": query(28)[:20], "empty": nil, "a compressed name": append(query(28)[:12], 0xc0, 0x0c, 0, 28, 0, 1),
	} {
		if noIPv6(q) != nil {
			t.Errorf("%s was answered locally", name)
		}
	}
}

// The DNS tunnel end to end, at each level: a server on a local UDP port, and a
// client that reaches it directly, through DNS queries, and through a
// "resolver" that passes nothing over 512 bytes.
func TestDNSTunnel(t *testing.T) {
	if testing.Short() {
		t.Skip("takes half a minute")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	if err := cfg.SetupDNS("t.example.com", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	code, err := testClient(cfg, "ana")
	if err != nil || CheckDNSCode(code) != nil || cfg.Save(path) != nil {
		t.Fatal("setup:", code, err)
	}
	free := func() *net.UDPConn {
		u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	probe := free()
	server := probe.LocalAddr().String()
	probe.Close()
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// One of the addresses is taken: the others are served all the same.
	busy := free()
	defer busy.Close()
	ready := make(chan error, 1)
	go func() {
		_ = sv.ServeDNS(ctx, at(busy.LocalAddr().String(), server), nil, func(_ []string, failed error) { ready <- failed })
	}()
	if failed := <-ready; failed == nil {
		t.Fatal("an address already in use was not reported")
	}

	// A resolver that forwards everything and drops answers over 512 bytes.
	narrow := free()
	defer narrow.Close()
	go func() {
		up := dnsServers([]string{server})[0]
		buf := make([]byte, 4096)
		for {
			n, from, err := narrow.ReadFrom(buf)
			if err != nil {
				return
			}
			query := append([]byte(nil), buf[:n]...)
			go func() {
				c, err := net.Dial("udp4", up.String())
				if err != nil {
					return
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				_, _ = c.Write(query)
				resp := make([]byte, 4096)
				if n, err := c.Read(resp); err == nil && n <= 512 {
					_, _ = narrow.WriteTo(resp[:n], from)
				}
			}()
		}
	}()

	dead := "127.0.0.1:9" // nothing answers there
	for _, tc := range []struct{ level, direct, resolver string }{
		{LevelPort53, server, dead},
		{LevelResolver, dead, server},
		{LevelSmall, dead, narrow.LocalAddr().String()},
	} {
		c := NewClient(nil, "")
		if err := c.SetDNS(code); err != nil {
			t.Fatal(err)
		}
		c.DNSDirect = tc.direct
		c.SetResolvers([]string{tc.resolver})
		up := make(chan struct{}, 1)
		c.OnState = func(state, _ string) {
			if state == "up" {
				select {
				case up <- struct{}{}:
				default:
				}
			}
		}
		cctx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- c.Run(cctx, ModeDNS) }()
		started := time.Now()
		select {
		case <-up:
		case err := <-done:
			t.Fatalf("%s: %v", tc.level, err)
		case <-time.After(40 * time.Second):
			t.Fatalf("%s: did not connect", tc.level)
		}
		if c.DNSLevel() != tc.level {
			t.Fatalf("connected at level %q, want %q", c.DNSLevel(), tc.level)
		}
		if took := time.Since(started); tc.level == LevelResolver && took > 5*time.Second {
			t.Fatalf("a network with only a resolver took %v", took)
		}
		st, err := c.Dial("speed", "down:60000")
		if err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		_ = st.SetDeadline(began.Add(60 * time.Second))
		n, err := io.Copy(io.Discard, st)
		if n != 60000 {
			t.Fatalf("%s: got %d of 60000 bytes: %v", tc.level, n, err)
		}
		t.Logf("%s: 60 KB down in %v", tc.level, time.Since(began).Round(time.Millisecond))
		if who := sv.Clients(); len(who) != 1 || who[0].Who != "ana" || !who[0].Connected {
			t.Fatalf("%s: server's clients: %+v", tc.level, who)
		}
		stop()
		<-done
	}

	// A code the server does not know is refused for good, not retried.
	other := &ServerConfig{DNS: &DNSConfig{Domain: cfg.DNS.Domain, Cert: cfg.DNS.Cert, Key: cfg.DNS.Key}}
	stranger, _ := testClient(other, "eve")
	c := NewClient(nil, "")
	_ = c.SetDNS(stranger)
	c.DNSDirect = server
	c.SetResolvers([]string{dead})
	rctx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	if err := c.Run(rctx, ModeDNS); !errors.Is(err, ErrDNSDenied) {
		t.Fatalf("unknown access code: %v", err)
	}
}

// A phone always downloads something in the background. On the slow line that DNS
// through a resolver is, whoever comes next must still get a turn soon.
func TestDNSShared(t *testing.T) {
	if testing.Short() {
		t.Skip("takes half a minute")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	if err := cfg.SetupDNS("t.example.com", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	code, err := testClient(cfg, "ana")
	if err != nil || cfg.Save(path) != nil {
		t.Fatal("setup:", err)
	}
	listen := func() *net.UDPConn {
		u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	probe := listen()
	server := probe.LocalAddr().(*net.UDPAddr)
	probe.Close()
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() {
		_ = sv.ServeDNS(ctx, at(server.String()), nil, func(_ []string, failed error) { ready <- failed })
	}()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	// A resolver like the public ones were seen to be on 2026-12-22: 300 ms there
	// and back, and one answer in eight never comes.
	far, up := listen(), listen()
	defer far.Close()
	defer up.Close()
	var client atomic.Pointer[net.UDPAddr]
	relay := func(in, out *net.UDPConn, loss float64, to func(from *net.UDPAddr) *net.UDPAddr) {
		buf := make([]byte, 4096)
		for {
			n, from, err := in.ReadFromUDP(buf)
			if err != nil {
				return
			}
			p, dst := bytes.Clone(buf[:n]), to(from)
			if mrand.Float64() < loss {
				continue
			}
			time.AfterFunc(150*time.Millisecond, func() { _, _ = out.WriteToUDP(p, dst) })
		}
	}
	go relay(far, up, 0, func(from *net.UDPAddr) *net.UDPAddr { client.Store(from); return server })
	go relay(up, far, 0.125, func(*net.UDPAddr) *net.UDPAddr { return client.Load() })

	c := NewClient(nil, "")
	if err := c.SetDNS(code); err != nil {
		t.Fatal(err)
	}
	c.DNSDirect = "127.0.0.1:9"
	c.SetResolvers([]string{far.LocalAddr().String()})
	isUp := make(chan struct{}, 8)
	c.OnState = func(state, _ string) {
		if state == "up" {
			isUp <- struct{}{}
		}
	}
	go func() { _ = c.Run(ctx, ModeDNS) }()
	select {
	case <-isUp:
	case <-time.After(40 * time.Second):
		t.Fatal("did not connect")
	}
	for range 3 {
		st, err := c.Dial("speed", "down:0")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		go func() { _, _ = io.Copy(io.Discard, st) }()
	}
	time.Sleep(8 * time.Second)
	before, began := c.Down.Load(), time.Now()
	var waits []time.Duration
	for range 5 {
		began := time.Now()
		st, err := c.Dial("speed", "ping")
		if err != nil {
			t.Fatal(err)
		}
		_ = st.SetDeadline(began.Add(30 * time.Second))
		b := []byte{1}
		if _, err = st.Write(b); err == nil {
			_, err = io.ReadFull(st, b)
		}
		st.Close()
		if err != nil {
			t.Fatalf("no answer beside three downloads after %v: %v", time.Since(began), err)
		}
		waits = append(waits, time.Since(began).Round(time.Millisecond))
	}
	t.Logf("answers beside three downloads took %v, at %d KB/s", waits, (c.Down.Load()-before)/1000/int64(max(1, time.Since(began).Seconds())))
	slices.Sort(waits)
	if waits[2] > 8*time.Second { // about 3 usually; without a fair share, never
		t.Fatal("too slow")
	}
}

// A server without a domain: its codes name its address, clients come in by QUIC
// or, where that does not get through, by TCP, and DNS queries get no answer.
func TestDirect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	if err := cfg.SetupDNS("", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	code, err := testClient(cfg, "ana")
	if err != nil || CheckDNSCode(code) != nil || !strings.HasPrefix(code, "127.0.0.1/") || cfg.Save(path) != nil {
		t.Fatal("setup:", code, err)
	}
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// Two ports: one with UDP taken by something that does not answer.
	free := func() *net.UDPConn {
		u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	open, deaf := free(), free()
	defer deaf.Close()
	quicAddr, tcpAddr := open.LocalAddr().String(), deaf.LocalAddr().String()
	open.Close()
	ready := make(chan []string, 1)
	go func() {
		_ = sv.ServeDNS(ctx, at(), []string{quicAddr, tcpAddr}, func(serving []string, _ error) { ready <- serving })
	}()
	if got := <-ready; len(got) != 3 {
		t.Fatalf("serving %v", got)
	}
	target, _ := parseDNSCode(code)
	for addr, want := range map[string]string{quicAddr: LevelDirect, tcpAddr: LevelTCP} {
		m, level, err := dnsDial(ctx, target, nil, addr, ModeHTTPS)
		if err != nil || level != want {
			t.Fatalf("%s: connected at level %q: %v", want, level, err)
		}
		st, err := m.Open()
		if err == nil {
			err = writeHeader(st, kindSpeed, "down:20000000")
		}
		if err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		if n, err := io.Copy(io.Discard, st); n != 20000000 {
			t.Fatalf("%s: got %d bytes: %v", want, n, err)
		}
		t.Logf("%s: 20 MB in %v", want, time.Since(began).Round(time.Millisecond))
		m.Close()
	}
	eve, _ := testClient(&ServerConfig{DNS: &DNSConfig{IP: "127.0.0.1", Cert: cfg.DNS.Cert, Key: cfg.DNS.Key}}, "eve")
	target, _ = parseDNSCode(eve)
	if _, _, err := dnsDial(ctx, target, nil, tcpAddr, ModeHTTPS); !errors.Is(err, ErrDNSDenied) {
		t.Fatalf("unknown access code: %v", err)
	}
	target, _ = parseDNSCode("127.0.0.1/" + strings.Repeat("a", 32))
	if m, _, err := dnsDial(ctx, target, nil, quicAddr, modeDirect); err == nil {
		m.Close()
		t.Fatal("a server with another certificate was accepted")
	}
}

// The order in which RunAuto tries the ways to the server.
func TestAutoRound(t *testing.T) {
	blocked := func(m Mode) error { return &UnavailableError{Mode: m} }
	silent := func(m Mode) error { return &UnavailableError{Mode: m, NoAnswer: true} }
	for name, tc := range map[string]struct {
		a     auto
		files bool
		join  error
		run   map[Mode]error
		want  string
	}{
		"nothing works":        {auto{code: true}, true, nil, nil, "direct call files text dns"},
		"no uploads":           {auto{}, false, nil, nil, "call text"},
		"the user picks":       {auto{code: true, ask: true}, true, nil, nil, "direct call"},
		"no WhatsApp here":     {auto{code: true, ask: true}, true, errors.New("no"), nil, "direct dns"},
		"unlinked":             {auto{code: true}, true, ErrUnlinked, nil, "direct"},
		"server down":          {auto{code: true}, true, nil, map[Mode]error{ModeCall: silent(ModeCall)}, "direct call dns"},
		"code refused":         {auto{code: true}, false, nil, map[Mode]error{modeDirect: ErrDNSDenied}, "direct call text"},
		"the network changed":  {auto{code: true}, true, nil, map[Mode]error{ModeFiles: errAgain}, "direct call files"},
		"stopped while direct": {auto{code: true}, true, nil, map[Mode]error{modeDirect: context.Canceled}, "direct"},
		"only a code":          {auto{code: true, ask: true}, false, nil, nil, "direct dns"},
		"only a code, refused": {auto{code: true}, false, nil, map[Mode]error{modeDirect: ErrDNSDenied}, "direct"},
	} {
		var tried []string
		a := tc.a
		a.run = func(m Mode) error {
			tried = append(tried, string(m))
			if err, ok := tc.run[m]; ok {
				return err
			}
			return blocked(m)
		}
		if !strings.HasPrefix(name, "only a code") {
			a.join = func(bool) error { return tc.join }
		}
		a.files = func() bool { return tc.files }
		a.own = func() bool { return true }
		a.letIn = func() bool { return false }
		a.skip = func(error) {}
		if err := a.round(); err == nil || strings.Join(tried, " ") != tc.want {
			t.Errorf("%s: tried %v, want %s (%v)", name, tried, tc.want, err)
		}
	}
}

// Port 53 takes packets from the whole internet: none may crash the server, or
// be answered by more than an answer's worth.
func FuzzDNSServer(f *testing.F) {
	domain, _ := dns.ParseName("t.example.com")
	ns, _ := dns.ParseName("ns-t.example.com")
	for _, small := range []bool{false, true} {
		name, _ := dnsQueryName(turbotunnel.NewClientID(), bytes.Repeat([]byte{7}, 100), domain)
		q, err := dnsWire(name, dns.RRTypeTXT, small)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(q)
	}
	plain := append([]byte{0, 9, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}, dnsWireName(domain)...)
	for _, kind := range []byte{1, 2, 6, 16} {
		f.Add(append(slices.Clone(plain), 0, kind, 0, 1))
	}
	tt := turbotunnel.NewQueuePacketConn(turbotunnel.DummyAddr{}, time.Minute)
	defer tt.Close()
	f.Fuzz(func(t *testing.T, p []byte) {
		d := &dnsServer{adm: &admin{path: "/nonexistent", cfg: &ServerConfig{}}, domain: domain, ns: ns,
			ip: netip.MustParseAddr("192.0.2.1"), tt: tt, ch: make(chan *dnsRecord, 1)}
		var out answersTo
		if d.handle(p, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 5353}, &out); out.n > 4096 {
			t.Fatalf("%d bytes for a question of %d", out.n, len(p))
		}
	})
}

// answersTo counts what is written to it.
type answersTo struct {
	net.PacketConn
	n int
}

func (a *answersTo) WriteTo(p []byte, _ net.Addr) (int, error) { a.n += len(p); return len(p), nil }

// What the DNS port lets through to the parser, and what it remembers.
func TestDNSGuards(t *testing.T) {
	domain, _ := dns.ParseName("t.example.com")
	name, _ := dnsQueryName(turbotunnel.NewClientID(), bytes.Repeat([]byte{7}, 100), domain)
	query, err := dnsWire(name, dns.RRTypeTXT, true)
	if err != nil || dnsQueryShape(query, len(domain)+dnsMaxDataLabels) != isDNS {
		t.Fatal("a tunnel query was turned away", err)
	}
	quicInitial := append([]byte{0xc3, 0, 0, 0, 1, 8}, make([]byte, 1194)...)
	if dnsQueryShape(quicInitial, 8) != notDNS || dnsQueryShape(nil, 8) != notDNS {
		t.Fatal("QUIC must be left to QUIC")
	}
	many := append([]byte{0, 0, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}, bytes.Repeat([]byte{1, 'a'}, 100)...)
	many = append(many, 0, 0, 16, 0, 1)
	pointer := []byte{0, 0, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0xc0, 12, 0, 16, 0, 1}
	for name, p := range map[string][]byte{"a name of 100 labels": many, "a compressed name": pointer, "a cut-off name": query[:40]} {
		if dnsQueryShape(p, 8) != badDNS {
			t.Errorf("%s was let through", name)
		}
	}
	// Strangers fill their own places only: who holds a code still gets in.
	cfg := &ServerConfig{DNS: &DNSConfig{Users: map[string]string{"ana": "00112233445566778899"}}}
	a := &admin{path: "/nonexistent", cfg: cfg}
	var peers dnsPeers
	admit := func(id turbotunnel.ClientID) bool {
		return peers.admit(id, func() bool { member, _ := a.dnsMember(id); return member })
	}
	for i := 0; i < dnsStrangers; i++ {
		if !admit(turbotunnel.NewClientID()) {
			t.Fatal("refused while there was room")
		}
	}
	if admit(turbotunnel.NewClientID()) || admit(dnsClientID("99887766554433221100", false)) {
		t.Fatal("one stranger too many was admitted")
	}
	for _, small := range []bool{false, true} {
		if id := dnsClientID("00112233445566778899", small); !admit(id) || dnsSmallClient(id) != small {
			t.Fatal("strangers kept a member out")
		}
	}
	// The same at the door for direct connections, by address.
	var door directDoor
	var leave func()
	for i := 0; i < directPerNet; i++ {
		var ok bool
		if leave, ok = door.enter(&net.TCPAddr{IP: net.IPv4(203, 0, 113, byte(i)), Port: 1}); !ok {
			t.Fatal("refused while there was room")
		}
	}
	if _, ok := door.enter(&net.UDPAddr{IP: net.IPv4(203, 0, 113, 200)}); ok {
		t.Fatal("one network took more than its part")
	}
	if _, ok := door.enter(&net.UDPAddr{IP: net.IPv4(203, 0, 114, 1)}); !ok {
		t.Fatal("one network kept another out")
	}
	leave()
	leave()
	if _, ok := door.enter(&net.UDPAddr{IP: net.IPv4(203, 0, 113, 200)}); !ok || door.total != directPerNet+1 {
		t.Fatal("a place was not given back once")
	}
	var ration dnsRation
	from := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 53}
	granted := 0
	for i := 0; i < 1000; i++ {
		if ration.allow(from) {
			granted++
		}
	}
	if granted > 2*dnsProbesPerNet { // the loop may straddle a second
		t.Fatalf("%d probe answers to one network at once", granted)
	}
}

// The server lists who is connected and who has just dropped; a client gone
// for good disappears, and one that comes back is the same entry again.
func TestClientList(t *testing.T) {
	a := &admin{cfg: &ServerConfig{Added: map[string]string{"ana": "rui"}}, sessions: map[*clientSession]struct{}{}, usage: map[string]map[int64][2]int64{}, totals: map[string][2]int64{}}
	sv := &Server{a}
	cs, leave := a.enter(visitor{who: "ana", how: "video call"}, func() {})
	_, second := a.enter(visitor{who: "ana", how: "video call"}, func() {}) // a redial overlapping the old session
	a.count(cs, 1000, 10)
	if got := sv.Clients(); len(got) != 1 || !got[0].Connected || got[0].Down != 1000 || len(got[0].Devices) != 2 || got[0].By != "rui" {
		t.Fatalf("connected: %+v", got)
	}
	leave()
	if got := sv.Clients(); len(got) != 1 || !got[0].Connected {
		t.Fatalf("one of two sessions ended: %+v", got)
	}
	second()
	if got := sv.Clients(); len(got) != 1 || got[0].Connected || got[0].Lost.IsZero() {
		t.Fatalf("just dropped: %+v", got)
	}
	a.lost["ana"] = time.Now().Add(-clientGrace - time.Second)
	if got := sv.Clients(); len(got) != 0 {
		t.Fatalf("gone for good, still listed: %+v", got)
	}
	a.enter(visitor{who: "ana", how: "files mode"}, func() {})
	if got := sv.Clients(); len(got) != 1 || !got[0].Connected || got[0].How != "files mode" || got[0].Down != 1000 {
		t.Fatalf("back again: %+v", got)
	}
}

// What each app used, and on which sites: the name comes from the first bytes that
// the app sends, however they are cut.
func TestUsed(t *testing.T) {
	var hello bytes.Buffer
	_ = tls.Client(readOnlyTo{&hello}, &tls.Config{ServerName: "i.ytimg.googlevideo.com"}).Handshake()
	c := NewClient(nil, "")
	device := User{UseShared, netip.MustParseAddr("192.168.43.7")}
	flow := func(who any, addr string, down int, sent ...[]byte) {
		user, ok := who.(User)
		if !ok {
			user.App = who.(int)
		}
		m := c.used.flow(user, addr)
		m.down(down)
		for _, p := range sent {
			m.up(p)
		}
		m.close()
	}
	b := hello.Bytes()
	flow(10001, "203.0.113.1:443", 1000, b[:5], b[5:60], b[60:])
	flow(10001, "203.0.113.2:80", 300, []byte("GET / HTTP/1.1\r\nHost: www.example.co.uk:80\r\n"), []byte("\r\n"))
	flow(10002, "203.0.113.3:443", 20, []byte{1, 2, 3})
	flow(10002, "203.0.113.3:5228", 5)
	flow(UseShared, "cdn.example.co.uk:443", 7, b)
	flow(device, "cdn.example.co.uk:443", 8, b)
	flow(10002, "203.0.113.4:443", 50, b) // the same site by another app
	flow(UseNames, "1.1.1.1:53", 9)
	flow(10001, "chrome.cloudflare-dns.com:443", 0) // the name servers are no sites
	flow(10001, "one.one.one.one:443", 0)
	apps, sites := c.Used()
	got := map[string]int64{}
	for _, u := range apps {
		got[u.User.String()] = u.Down
	}
	for _, u := range sites {
		got[fmt.Sprint(u.User, " ", u.Site)] = u.Down
	}
	want := map[string]int64{"10001": 1300, "10002": 75, "-2": 7, "-2@192.168.43.7": 8, "-2@192.168.43.7 example.co.uk": 8, "-4": 9, "10001 googlevideo.com": 1000,
		"10002 googlevideo.com": 50, "10001 example.co.uk": 300, "-2 example.co.uk": 7, "10002 203.0.113.3": 25}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if sites[0].Site != "googlevideo.com" || sites[0].Up != int64(len(b)) {
		t.Fatalf("first site: %+v", sites[0])
	}

	// A site that talks on stays where it is, one that comes back is a new visit.
	first := c.used.site(User{App: 10001}, "googlevideo.com")
	first.talk()
	if _, again := c.Used(); again[0].Began != sites[0].Began {
		t.Fatal("a site that never paused began again")
	}
	first.last.Add(-int64(useQuiet) - 1)
	c.used.flow(User{App: 10001}, "googlevideo.com:1").down(0) // the end of a flow
	if _, again := c.Used(); again[0].Began != sites[0].Began {
		t.Fatal("a site that only hung up began again")
	}
	first.talk()
	if _, again := c.Used(); again[len(again)-1].Site != "googlevideo.com" || again[len(again)-1].App != 10001 {
		t.Fatalf("a site that came back is not the last to begin: %+v", again)
	}

	// Neither sites nor devices pile up, and the newest site always has its place.
	for i := range useSites + 5 {
		flow(User{UseShared, netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})}, fmt.Sprintf("n%d.com:443", i), 1)
	}
	apps, sites = c.Used()
	if len(sites) != useSites || sites[len(sites)-1].Site != fmt.Sprintf("n%d.com", useSites+4) || len(apps) > useDevices+5 {
		t.Fatalf("%d sites, the last %+v; %d users", len(sites), sites[len(sites)-1], len(apps))
	}
}

// readOnlyTo is a connection that keeps what is written and has nothing to read.
type readOnlyTo struct{ b *bytes.Buffer }

func (r readOnlyTo) Write(p []byte) (int, error)    { return r.b.Write(p) }
func (readOnlyTo) Read([]byte) (int, error)         { return 0, io.EOF }
func (readOnlyTo) Close() error                     { return nil }
func (readOnlyTo) LocalAddr() net.Addr              { return linkAddr{} }
func (readOnlyTo) RemoteAddr() net.Addr             { return linkAddr{} }
func (readOnlyTo) SetDeadline(time.Time) error      { return nil }
func (readOnlyTo) SetReadDeadline(time.Time) error  { return nil }
func (readOnlyTo) SetWriteDeadline(time.Time) error { return nil }

// Strangers cannot pile up connections on the DNS port, nor keep members out
// once they are gone, and replacing a leaked code ends the session made with it.
func TestDNSStrangers(t *testing.T) {
	if testing.Short() {
		t.Skip("takes ten seconds")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	if err := cfg.SetupDNS("t.example.com", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	code, err := testClient(cfg, "ana")
	if err != nil || cfg.Save(path) != nil {
		t.Fatal("setup:", err)
	}
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	addr := u.LocalAddr()
	u.Close()
	ready := make(chan struct{})
	go func() { _ = sv.ServeDNS(ctx, at(addr.String()), nil, func([]string, error) { close(ready) }) }()
	<-ready

	target, _ := parseDNSCode(code)
	var strangers []*quic.Conn
	for range directPerNet + 8 {
		if conn, err := quic.DialAddr(ctx, addr.String(), target.clientTLS(alpn), directQUICConf); err == nil {
			strangers = append(strangers, conn)
		}
	}
	if len(strangers) != directPerNet {
		t.Fatalf("%d connections without a login were taken, want %d", len(strangers), directPerNet)
	}
	for _, conn := range strangers {
		_ = conn.CloseWithError(0, "")
	}
	time.Sleep(500 * time.Millisecond)
	m, err := dnsDialQUIC(ctx, target, addr.String())
	if err != nil {
		t.Fatal("a member was kept out after the strangers left:", err)
	}
	defer m.Close()
	cfg.forget("ana")
	if again, err := testClient(cfg, "ana"); err != nil || again == code || cfg.Save(path) != nil {
		t.Fatal("the code was not replaced", err)
	}
	select {
	case <-m.Done():
	case <-time.After(8 * time.Second):
		t.Fatal("the session of a replaced code stayed open")
	}
}

// Over TCP a stranger gets no more streams than a login takes, and a member as
// many as ever, whose windows share a limit.
func TestMuxMemory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	if err := cfg.SetupDNS("", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	code, err := testClient(cfg, "ana")
	if err != nil || cfg.Save(path) != nil {
		t.Fatal("setup:", err)
	}
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	d := &dnsServer{adm: sv.adm}
	go func() { _ = d.acceptTCP(l, cfg.DNS) }()

	target, _ := parseDNSCode(code)
	conn, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := dnsStack(conn, func(c net.Conn) *tls.Conn { return tls.Client(c, target.clientTLS(alpnTCP)) }, true)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if st, err := stranger.Open(); err == nil {
			_, _ = st.Write([]byte{kindAuth})
		}
	}
	select {
	case <-stranger.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a stranger may open any number of streams")
	}

	member, err := dnsDialTCP(ctx, target, l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer member.Close()
	for i := range 300 {
		st, err := member.Open()
		if err == nil {
			_ = st.SetDeadline(time.Now().Add(5 * time.Second))
			err = writeHeader(st, kindSpeed, "ping")
		}
		if err == nil {
			_, err = st.Write([]byte{1})
		}
		if err == nil {
			_, err = io.ReadFull(st, make([]byte, 1))
		}
		if err != nil {
			t.Fatalf("a member's stream %d: %v", i, err)
		}
	}

	m := &muxMemory{}
	m.member.Store(true)
	one, _ := m.stream()
	two, _ := m.stream()
	for _, s := range []yamux.MemoryManager{one, two} {
		if s.ReserveMemory(256<<10, 255) != nil {
			t.Fatal("a stream was refused")
		}
	}
	if one.ReserveMemory(muxGrowth, 128) != nil || two.ReserveMemory(1, 128) == nil {
		t.Fatal("the windows do not share a limit")
	}
	one.Done()
	if two.ReserveMemory(muxGrowth, 128) != nil {
		t.Fatal("a closed stream's share was not given back")
	}
}

func TestDNSNames(t *testing.T) {
	for _, bad := range []string{"https://t.example.com", "example.com", "example.com.br", "t. example.com", "com", "", "t.exa_mple.com", "t.example.com/x"} {
		if err := new(ServerConfig).SetupDNS(bad, ""); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	for good, own := range map[string]string{"T.Example.com.": "example.com", "t.example.com.br": "example.com.br", "t.vpn.example.com": "example.com"} {
		c := new(ServerConfig)
		if err := c.SetupDNS(good, ""); err != nil || c.DNS.Registered() != own {
			t.Errorf("%q: %v, %+v", good, err, c.DNS)
		}
	}
}

// A change of network ends the attempt that is under way, and only that one.
func TestConnectingMoved(t *testing.T) {
	c := NewClient(nil, "")
	ctx, moved := c.connecting(context.Background(), time.Minute)
	c.NetworkChanged()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("the attempt went on after the network changed")
	}
	if !moved() {
		t.Fatal("the change was not reported")
	}
	ctx, moved = c.connecting(context.Background(), time.Minute)
	if ctx.Err() != nil || moved() {
		t.Fatal("one change ended two attempts")
	}
}

// What check says about the domain's two DNS records, asked at a made-up internet.
func TestCheckRecords(t *testing.T) {
	d := &DNSConfig{Domain: "f.example.com", IP: "203.0.113.7"}
	name := dnsmessage.MustNewName
	ns := func(owner, host string) dnsmessage.Resource {
		return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: name(owner), Type: dnsmessage.TypeNS}, Body: &dnsmessage.NSResource{NS: name(host)}}
	}
	a := func(ip ...byte) dnsmessage.Resource {
		return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: name("x."), Type: dnsmessage.TypeA}, Body: &dnsmessage.AResource{A: [4]byte(ip)}}
	}
	good, right := []dnsmessage.Resource{a(203, 0, 113, 7)}, []dnsmessage.Resource{ns("F.example.com.", "ns-f.example.com.")}
	for what, tc := range map[string]struct {
		a, ns        []dnsmessage.Resource
		gone         bool
		known, wrong bool
		says         string
	}{
		"all right":         {a: good, ns: right, known: true},
		"no A record":       {ns: right, known: true, wrong: true, says: "A record ns-f.example.com, with the value 203.0.113.7, is missing"},
		"no NS record":      {a: good, known: true, wrong: true, says: "NS record f.example.com, with the value ns-f.example.com, is missing"},
		"another address":   {a: []dnsmessage.Resource{a(192, 0, 2, 1)}, ns: right, known: true, wrong: true, says: "has the value 192.0.2.1"},
		"another name":      {a: good, ns: []dnsmessage.Resource{ns("f.example.com.", "fns.example.com.")}, known: true, wrong: true, says: "Change it to ns-f.example.com"},
		"one too many":      {a: good, ns: append(right, ns("f.example.com.", "fns.example.com.")), known: true, wrong: true, says: "Keep only"},
		"no such domain":    {gone: true, known: true, wrong: true, says: "does not exist"},
		"kept elsewhere":    {a: good, ns: []dnsmessage.Resource{ns("com.", "a.example.")}},
		"names the servers": {a: good, ns: []dnsmessage.Resource{ns("example.com.", "a.example.")}, known: true, wrong: true, says: "NS record f.example.com, with"},
	} {
		ask := func(server, q string, typ dnsmessage.Type) (*dnsmessage.Message, error) {
			m := new(dnsmessage.Message)
			switch server + " " + q {
			case "192.0.2.53 ns-f.example.com":
				m.Answers = tc.a
			case "192.0.2.53 f.example.com":
				m.Authorities = tc.ns
			case "8.8.8.8 example.com":
				if m.Answers = []dnsmessage.Resource{ns("example.com.", "a.example.")}; tc.gone {
					m.Answers, m.RCode = nil, dnsmessage.RCodeNameError
				}
			case "8.8.8.8 a.example":
				m.Answers = []dnsmessage.Resource{a(192, 0, 2, 53)}
			default:
				return nil, errors.New("no answer")
			}
			return m, nil
		}
		said := ""
		known, wrong := d.checkRecords(ask, func(good bool, format string, args ...any) {
			if !good {
				said += fmt.Sprintf(format, args...)
			}
		})
		if known != tc.known || wrong != tc.wrong || !strings.Contains(said, tc.says) || (said == "") != (tc.says == "") {
			t.Errorf("%s: known %v, wrong %v: %s", what, known, wrong, said)
		}
	}
}

// A resolver that leaves the first question open does not cost the straight way.
func TestFindServerAsksAgain(t *testing.T) {
	sock, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	go func() {
		buf := make([]byte, 512)
		for asked := 0; ; asked++ {
			n, from, err := sock.ReadFrom(buf)
			if err != nil {
				return
			}
			q, err := dns.MessageFromWireFormat(buf[:n])
			if err != nil || asked == 0 {
				continue
			}
			q.Flags |= 0x8000
			q.Answer = []dns.RR{{Name: q.Question[0].Name, Type: 1, Class: 1, Data: []byte{203, 0, 113, 7}}}
			b, _ := q.WireFormat()
			_, _ = sock.WriteTo(b, from)
		}
	}()
	domain, _ := dns.ParseName("t.example.com")
	if got := dnsFindServer(t.Context(), domain, []net.Addr{sock.LocalAddr()}); got != "203.0.113.7" {
		t.Errorf("found %q", got)
	}
}
