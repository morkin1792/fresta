package core

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// An update of the server restarts it. Clients have to notice and come back by
// themselves, by every way: whoever started the update may be one of them.
func TestServerRestart(t *testing.T) {
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	if err := cfg.SetupDNS("t.example.com", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	code, err := testClient(cfg, "ana")
	if err != nil || cfg.Save(path) != nil {
		t.Fatal(err)
	}
	u, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := u.LocalAddr().String()
	u.Close()
	start := func() (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		sv, err := NewServer(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		ready, done := make(chan error, 1), make(chan struct{})
		go func() {
			_ = sv.ServeDNS(ctx, at(addr), nil, func(_ []string, failed error) { ready <- failed })
			close(done)
		}()
		if err := <-ready; err != nil {
			t.Fatal(err)
		}
		return func() { cancel(); <-done; time.Sleep(100 * time.Millisecond) }
	}
	for _, level := range []string{LevelPort53, LevelResolver} {
		stop := start()
		c := NewClient(nil, "")
		if err := c.SetDNS(code); err != nil {
			t.Fatal(err)
		}
		if c.DNSDirect = addr; level == LevelResolver {
			c.DNSDirect = "127.0.0.1:9"
			c.SetResolvers([]string{addr})
		}
		up := make(chan struct{}, 9)
		c.OnState = func(state, detail string) {
			if state == "up" {
				up <- struct{}{}
			} else if state != "connecting" {
				t.Logf("%s: %s", state, detail)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() { _ = c.Run(ctx, ModeDNS) }()
		<-up
		if c.DNSLevel() != level {
			t.Fatalf("connected at level %q, want %q", c.DNSLevel(), level)
		}
		time.Sleep(2 * time.Second)
		stop()
		stop = start()
		began := time.Now()
		select {
		case <-up:
			t.Logf("%s: back after %v", level, time.Since(began).Round(10*time.Millisecond))
		case <-time.After(30 * time.Second):
			t.Errorf("%s: not back after 30 s", level)
		}
		cancel()
		stop()
	}
}

// A server that is told to end says so to everybody connected straight to it. Whoever
// is not told, and sends nothing meanwhile, finds out only after 30 seconds.
func TestServerEndIsTold(t *testing.T) {
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	_ = cfg.SetupDNS("", "127.0.0.1")
	code, err := testClient(cfg, "ana")
	if err != nil || cfg.Save(path) != nil {
		t.Fatal(err)
	}
	target, err := parseDNSCode(code)
	if err != nil {
		t.Fatal(err)
	}
	u, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := u.LocalAddr().String()
	u.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() {
		_ = sv.ServeDNS(ctx, at(addr), nil, func(_ []string, failed error) { ready <- failed })
	}()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	var clients []mux
	for range 20 {
		m, err := dnsDialQUIC(context.Background(), target, addr)
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		clients = append(clients, m)
	}
	cancel()
	late := time.After(5 * time.Second)
	for i, m := range clients {
		select {
		case <-m.Done():
		case <-late:
			t.Fatalf("client %d of %d was not told", i+1, len(clients))
		}
	}
}

// A resolver that carried large answers may ask the server for small ones from one
// moment to the next: BIND does, for minutes, after a server was slow to answer. What
// is under way has to go on; and a session begun meanwhile must be able to grow later.
func TestDNSAnswersShrink(t *testing.T) {
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	_ = cfg.SetupDNS("t.example.com", "127.0.0.1")
	code, _ := testClient(cfg, "ana")
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	listen := func() net.PacketConn {
		u, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	u := listen()
	server := u.LocalAddr()
	u.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() {
		_ = sv.ServeDNS(ctx, at(server.String()), nil, func(_ []string, failed error) { ready <- failed })
	}()
	<-ready

	var small atomic.Bool
	var client atomic.Value
	near, far := listen(), listen()
	defer near.Close()
	defer far.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := near.ReadFrom(buf)
			if err != nil {
				return
			}
			client.Store(from)
			if small.Load() { // the size it allows is in the record at the end
				binary.BigEndian.PutUint16(buf[n-8:], 512)
			}
			_, _ = far.WriteTo(buf[:n], server)
		}
	}()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, _, err := far.ReadFrom(buf)
			if err != nil {
				return
			}
			time.Sleep(200 * time.Microsecond) // some 5000 a second
			_, _ = near.WriteTo(buf[:n], client.Load().(net.Addr))
		}
	}()

	for _, begin := range []bool{false, true} {
		small.Store(begin)
		c := NewClient(nil, "")
		_ = c.SetDNS(code)
		c.DNSDirect = "127.0.0.1:9"
		c.SetResolvers([]string{near.LocalAddr().String()})
		up := make(chan struct{}, 9)
		c.OnState = func(state, detail string) {
			if state == "up" {
				up <- struct{}{}
			} else if state != "connecting" {
				t.Logf("%s: %s", state, detail)
			}
		}
		cctx, stop := context.WithCancel(ctx)
		go func() { _ = c.Run(cctx, ModeDNS) }()
		<-up
		if c.DNSLevel() != LevelResolver {
			t.Fatalf("connected at level %q", c.DNSLevel())
		}
		st, err := c.Dial("speed", "down:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, st) }()
		for _, now := range []bool{begin, !begin, begin} {
			small.Store(now)
			time.Sleep(time.Second)
			before := c.Down.Load()
			time.Sleep(2 * time.Second)
			rate := (c.Down.Load() - before) / 2000
			t.Logf("small answers %v: %d KB/s", now, rate)
			if rate < 20 { // how fast depends on this machine; what must not be is that it stops
				t.Errorf("small answers %v: only %d KB/s", now, rate)
			}
		}
		stop()
	}
}
