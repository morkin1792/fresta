package core

import (
	"crypto/rand"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"
)

// slowConn passes on about 200 KB a second, and counts them.
type slowConn struct {
	net.Conn
	passed atomic.Int64
}

func (c *slowConn) Write(p []byte) (int, error) {
	time.Sleep(time.Duration(len(p)) * time.Second / 200e3)
	n, err := c.Conn.Write(p)
	c.passed.Add(int64(n))
	return n, err
}

// Beside a download, what a page asks for must not wait behind all that yamux took.
func TestGate(t *testing.T) {
	near, far := net.Pipe()
	slow := &slowConn{Conn: near}
	gate := newYamuxGate(slow)
	conf := yamux.DefaultConfig()
	conf.MaxMessageSize, conf.LogOutput = 1<<10, io.Discard
	ys, err := yamux.Server(gate, conf, nil)
	if err != nil {
		t.Fatal(err)
	}
	yc, err := yamux.Client(far, conf, nil)
	if err != nil {
		t.Fatal(err)
	}
	server, client := yamuxMux{y: ys, gate: gate}, yamuxMux{y: yc}
	defer client.Close()
	ended := make(chan struct{})
	go func() { // the first stream is a download, the others an echo
		st, err := server.Accept()
		if err != nil {
			return
		}
		go func() {
			defer close(ended)
			buf := make([]byte, 32<<10)
			_, _ = rand.Read(buf)
			for err == nil {
				_, err = st.Write(buf)
			}
		}()
		for {
			st, err := server.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(st, st) }()
		}
	}()
	down, err := client.Open()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = down.Write([]byte{1})
	if _, err := io.CopyN(io.Discard, down, 100<<10); err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, down)
	for range 5 {
		before := slow.passed.Load()
		st, err := client.Open()
		if err != nil {
			t.Fatal(err)
		}
		b := []byte{1}
		_, _ = st.Write(b)
		if _, err := io.ReadFull(st, b); err != nil {
			t.Fatal(err)
		}
		if ahead := slow.passed.Load() - before; ahead > 20<<10 {
			t.Errorf("%d bytes of the download went first", ahead)
		}
		st.Close()
	}
	server.Close() // must let go of who waits at the gate
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the download's writer still hangs")
	}
}

// A resolver that takes only so many queries is asked less, and more again later.
func TestDNSWayMissed(t *testing.T) {
	w := dnsWay{limit: dnsMostMax, most: dnsMostStart}
	now := time.Now()
	for i := range 300 { // for a moment nothing comes back
		w.tally(i < 100 || i >= 200, now)
	}
	if w.most != dnsMostStart {
		t.Fatalf("a short silence made it %d", w.most)
	}
	for i := range 1500 { // three of four are dropped
		now = now.Add(5 * time.Millisecond)
		w.tally(i%4 == 0, now)
	}
	if w.most > 8 {
		t.Fatalf("still %d at a time", w.most)
	}
	few := w.most
	w.least = [2]time.Duration{50 * time.Millisecond, 50 * time.Millisecond} // everything is slow now, for whatever reason
	for i := range 200 {
		now = now.Add(20 * time.Millisecond)
		w.tally(true, now)
		w.open = w.most
		w.answered(dnsAsked{at: now.Add(-400 * time.Millisecond), kind: i % 2}, now, true)
	}
	if w.most < dnsMostMin {
		t.Fatalf("stuck at %d", w.most)
	}
	w.least = [2]time.Duration{}
	w.delay = [2]time.Duration{}
	for i := range 2000 { // one of six is lost, as on some good ways
		now = now.Add(5 * time.Millisecond)
		w.tally(i%6 != 0, now)
		w.open = w.most
		w.answered(dnsAsked{at: now.Add(-200 * time.Millisecond)}, now, true)
	}
	if w.most < few+20 {
		t.Fatalf("only %d at a time, after %d", w.most, few)
	}
}
