package core

import (
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fresta/dnstt/dns"
	"fresta/dnstt/turbotunnel"
)

// tuneListen takes a port that is free for both TCP and UDP.
func tuneListen(t *testing.T) (net.Listener, net.PacketConn) {
	for range 20 {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if u, err := net.ListenPacket("udp4", l.Addr().String()); err == nil {
			return l, u
		}
		l.Close()
	}
	t.Fatal("no free port")
	return nil, nil
}

// tuneServer runs a server with DNS for the test, and returns its address and the codes of two clients.
func tuneServer(t *testing.T) (server, code, other string) {
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	_ = cfg.SetupDNS("t.example.com", "127.0.0.1")
	code, _ = testClient(cfg, "ana")
	other, _ = testClient(cfg, "rui")
	_ = cfg.Save(path)
	l, u := tuneListen(t)
	server = u.LocalAddr().String()
	l.Close()
	u.Close()
	sv, err := NewServer(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() {
		_ = sv.ServeDNS(t.Context(), func() []string { return []string{server} }, nil, func(_ []string, f error) { ready <- f })
	}()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	return server, code, other
}

// tuneResolver is a resolver that asks server, over TCP where the answer is cut and it can
// (goesTCP), and drops what is more than most answers a second over UDP. Where takesTCP it can be asked
// over TCP too; large counts the answers of more than 4 KB that went out so.
func tuneResolver(t *testing.T, server string, most int, takesTCP, goesTCP bool, large *atomic.Int32) string {
	l, relay := tuneListen(t)
	t.Cleanup(func() { l.Close(); relay.Close() })
	framed := func(b []byte) []byte { return append(binary.BigEndian.AppendUint16(nil, uint16(len(b))), b...) }
	ask := func(q []byte) []byte {
		c, _ := net.Dial("udp4", server)
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write(q)
		r := make([]byte, 65535)
		n, err := c.Read(r)
		if err != nil {
			return nil
		}
		if r[2]&2 != 0 {
			if !goesTCP {
				return nil
			}
			tc, err := net.Dial("tcp4", server)
			if err != nil {
				return nil
			}
			defer tc.Close()
			_ = tc.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = tc.Write(framed(q))
			if _, err := io.ReadFull(tc, r[:2]); err != nil {
				return nil
			}
			if n, err = io.ReadFull(tc, r[:binary.BigEndian.Uint16(r)]); err != nil {
				return nil
			}
		}
		return r[:n]
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for takesTCP {
					q, head := make([]byte, 1024), make([]byte, 2)
					if _, err := io.ReadFull(c, head); err != nil {
						return
					}
					q = q[:binary.BigEndian.Uint16(head)]
					if _, err := io.ReadFull(c, q); err != nil {
						return
					}
					r := ask(q)
					if r == nil {
						return
					}
					if len(r) > 4096 {
						large.Add(1)
					}
					_, _ = c.Write(framed(r))
				}
			}()
		}
	}()
	var mu sync.Mutex
	var next time.Time
	allow := func() bool {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if next.After(now) {
			return false
		}
		if early := now.Add(-100 * time.Millisecond); next.Before(early) {
			next = early
		}
		next = next.Add(time.Second / time.Duration(most))
		return true
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := relay.ReadFrom(buf)
			if err != nil {
				return
			}
			q := append([]byte(nil), buf[:n]...)
			go func() {
				if r := ask(q); r != nil && allow() {
					_, _ = relay.WriteTo(r, from)
				}
			}()
		}
	}()
	return l.Addr().String()
}

// tuneClient connects through a resolver only.
func tuneClient(t *testing.T, code, resolver string) *Client {
	c := NewClient(nil, "")
	_ = c.SetDNS(code)
	c.DNSDirect = "127.0.0.1:9"
	c.SetResolvers([]string{resolver})
	up := make(chan struct{}, 9)
	c.OnState = func(s, _ string) {
		if s == "up" {
			up <- struct{}{}
		}
	}
	go func() { _ = c.Run(t.Context(), ModeDNS) }()
	select {
	case <-up:
	case <-time.After(25 * time.Second):
		t.Fatal("not connected")
	}
	return c
}

// A client has its answers sent by the resolver's TCP, and larger, and the rest go on as
// they were.
func TestDNSTune(t *testing.T) {
	server, code, other := tuneServer(t)
	relay := tuneResolver(t, server, 1e6, false, true, nil)
	fetch := func(c *Client) {
		t.Helper()
		st, err := c.Dial("speed", "down:200000")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		_ = st.SetDeadline(time.Now().Add(20 * time.Second))
		if n, err := io.Copy(io.Discard, st); n != 200000 {
			t.Fatalf("got %d, %v", n, err)
		}
	}
	a, b := tuneClient(t, code, relay), tuneClient(t, other, relay)
	if r, err := a.Tune(`{"Cut":true,"TCPAnswer":3000,"First":true,"Hold":99999,"Window":64}`); err != nil || !strings.Contains(r, `"Hold":3000`) {
		t.Fatal(r, err)
	}
	fetch(a)
	fetch(b)
	if r, _ := a.Tune(""); strings.Contains(r, `"tcp":0`) || strings.Contains(r, `"cut":0`) {
		t.Fatal("not over TCP: ", r)
	}
	if r, err := b.Tune(""); !strings.Contains(r, `"tcp":0`) || !strings.Contains(r, `"Hold":400`) {
		t.Fatal("the other client is changed too: ", r, err)
	}
	for _, what := range []string{`{"Keep":20,"Hold":1000,"Same":true}`, `{"Keep":0,"Copies":2,"CopyAfter":100,"Answer":1380,"Packet":1100}`} {
		if r, err := b.Tune(what); err != nil || strings.HasPrefix(r, "error") {
			t.Fatal(r, err)
		}
		fetch(b)
	}
	if r, _ := a.Tune("{"); !strings.HasPrefix(r, "error") {
		t.Fatal(r)
	}
}

func TestDNSTuneProbe(t *testing.T) {
	id := turbotunnel.ClientID{1, 2, 3, 4, 5, 6, 7, 8}
	d := &dnsServer{}
	ask := func(n string) []byte {
		return d.tuneProbe([][]byte{[]byte("PM-" + strings.ToLower(dnsBase32.EncodeToString(id[:]))), []byte(n), []byte("x")}, 1232)
	}
	if ask("900") != nil {
		t.Fatal("answered somebody without a session")
	}
	s := &dnsSession{}
	d.again.Store(id, s)
	d.peers.admit(id, func() bool { return true })
	if ask("900") != nil {
		t.Fatal("answered before the login")
	}
	d.peers.keep(id)
	if ask("900") != nil {
		t.Fatal("answered without being told to")
	}
	tune := dnsTuneUsual
	tune.Probes = 100
	s.again.tune.Store(&tune)
	if b := ask("900"); len(b) != 900 || binary.BigEndian.Uint32(b) != 1 {
		t.Fatalf("%d bytes", len(b))
	}
	if b := ask("9000"); len(b) > 1232 || binary.BigEndian.Uint32(b) != 2 {
		t.Fatalf("%d bytes", len(b))
	}
	if ask("9x") != nil {
		t.Fatal("answered nonsense")
	}
}

func TestDNSSame(t *testing.T) {
	var d dnsSame
	now := time.Now()
	name := func(s string) dns.Name { n, _ := dns.ParseName(s); return n }
	for i := range 2 * dnsSameMost {
		d.put(name(strconv.Itoa(i)+".x"), []byte{1}, now)
	}
	if len(d.by) > dnsSameMost {
		t.Fatal("remembers too much: ", len(d.by))
	}
	d.put(name("Ab.x"), []byte{7}, now)
	if b := d.get(name("aB.x"), now); len(b) != 1 || b[0] != 7 {
		t.Fatal(b)
	}
	if d.get(name("ab.x"), now.Add(time.Minute)) != nil || d.get(name("other.x"), now) != nil {
		t.Fatal("answered with what is old or another's")
	}
}

// Where little gets through over UDP the client goes over to TCP, if the resolver can do that.
func TestDNSOverTCP(t *testing.T) {
	for _, tc := range []struct {
		name              string
		most              int
		takesTCP, goesTCP bool
		over              bool
	}{
		{"slow", 60, true, true, true},
		{"good", 1e6, true, true, false},
		{"no TCP", 60, false, true, false},
		{"TCP only to the resolver", 60, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, code, _ := tuneServer(t)
			var large atomic.Int32
			relay := tuneResolver(t, server, tc.most, tc.takesTCP, tc.goesTCP, &large)
			c := tuneClient(t, code, relay)
			fetch := func() bool {
				st, err := c.Dial("speed", "down:30000")
				if err != nil {
					time.Sleep(200 * time.Millisecond) // the session may have ended, as it should
					return false
				}
				defer st.Close()
				_ = st.SetDeadline(time.Now().Add(10 * time.Second))
				n, _ := io.Copy(io.Discard, st)
				return n == 30000
			}
			for end := time.Now().Add(15 * time.Second); time.Now().Before(end) && large.Load() <= 20; {
				fetch()
			}
			if over := large.Load() > 20; over != tc.over {
				t.Fatalf("%d large answers over TCP", large.Load())
			}
			v, known := dnsTCPKnown.Load(relay)
			if seen, _ := v.(dnsTCPSeen); known != (tc.takesTCP && tc.most < 100) || seen.works != tc.over {
				t.Fatal(known, seen)
			}
			for end := time.Now().Add(40 * time.Second); !fetch(); { // and the way still works
				if time.Now().After(end) {
					t.Fatal("nothing gets through")
				}
			}
		})
	}
}
