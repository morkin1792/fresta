package core

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"fresta/dnstt/dns"
	"fresta/dnstt/turbotunnel"
)

// A client has its answers sent by the resolver's TCP, and larger, and the rest go on as
// they were.
func TestDNSTune(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	_ = cfg.SetupDNS("t.example.com", "127.0.0.1")
	code, _ := testClient(cfg, "ana")
	other, _ := testClient(cfg, "rui")
	_ = cfg.Save(path)
	listen := func() *net.UDPConn {
		u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	u := listen()
	server := u.LocalAddr().String()
	u.Close()
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() {
		_ = sv.ServeDNS(ctx, func() []string { return []string{server} }, nil, func(_ []string, f error) { ready <- f })
	}()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	relay := listen()
	defer relay.Close()
	go func() { // a resolver
		buf := make([]byte, 4096)
		for {
			n, from, err := relay.ReadFrom(buf)
			if err != nil {
				return
			}
			q := append([]byte(nil), buf[:n]...)
			go func() {
				c, _ := net.Dial("udp4", server)
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				_, _ = c.Write(q)
				r := make([]byte, 65535)
				n, err := c.Read(r)
				if err != nil {
					return
				}
				if r[2]&2 != 0 {
					tc, err := net.Dial("tcp4", server)
					if err != nil {
						return
					}
					defer tc.Close()
					_ = tc.SetDeadline(time.Now().Add(3 * time.Second))
					_, _ = tc.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(q))), q...))
					if _, err := io.ReadFull(tc, r[:2]); err != nil {
						return
					}
					if n, err = io.ReadFull(tc, r[:binary.BigEndian.Uint16(r)]); err != nil {
						return
					}
				}
				_, _ = relay.WriteTo(r[:n], from)
			}()
		}
	}()
	connect := func(code string) *Client {
		c := NewClient(nil, "")
		_ = c.SetDNS(code)
		c.DNSDirect = "127.0.0.1:9"
		c.SetResolvers([]string{relay.LocalAddr().String()})
		up := make(chan struct{}, 9)
		c.OnState = func(s, _ string) {
			if s == "up" {
				up <- struct{}{}
			}
		}
		go func() { _ = c.Run(ctx, ModeDNS) }()
		select {
		case <-up:
		case <-time.After(25 * time.Second):
			t.Fatal("not connected")
		}
		return c
	}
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
	a, b := connect(code), connect(other)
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
