package core

import (
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"github.com/polymorfa/hypermeow/types"
	"github.com/rs/zerolog"
)

// A network that takes the connection and says nothing must not hold up a stop, or
// the change to a network that works.
func TestLoginStops(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s, err := Open(t.Context(), t.TempDir()+"/client.db", zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	s.wa.Store.ID = &types.JID{User: "100", Device: 1, Server: types.DefaultUserServer}
	s.current.Store(true) // ask nobody for the version
	s.wa.SocketConfig = &whatsmeow.SocketConfig{URL: "ws://" + l.Addr().String() + "/"}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Connect(ctx) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("it says that it is connected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still connecting after the stop")
	}
}

// On a line where one frame takes longer than the wait for its ack, each is sent once;
// and a blob that is still coming in is not asked for again.
func TestMsgSlowLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := &msgConn{}, &msgConn{}
		var sent, asked atomic.Int64
		a.send = func(_ context.Context, field string, doc *waE2E.DocumentMessage) error {
			n := len(doc.GetJPEGThumbnail())
			time.Sleep(time.Duration(n) * time.Second / (4 << 10))
			sent.Add(int64(n))
			seq, ack, _ := strings.Cut(field, ":")
			b.onFrame(seq, ack, doc)
			return nil
		}
		b.send = func(_ context.Context, field string, doc *waE2E.DocumentMessage) error {
			time.Sleep(150 * time.Millisecond)
			seq, ack, _ := strings.Cut(field, ":")
			if strings.HasSuffix(ack, "!") {
				asked.Add(1)
			}
			a.onFrame(seq, ack, doc)
			return nil
		}
		a.start()
		b.start()
		const size = 512 << 10
		go func() { _, _ = a.Write(make([]byte, size)) }()
		if _, err := io.ReadFull(b, make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		if n := sent.Load(); n != size {
			t.Errorf("%d bytes were sent for %d", n, size)
		}
		b.mu.Lock()
		b.coming[b.next] = true
		next := b.next
		b.mu.Unlock()
		b.deliver(next+1, []byte("after the blob"))
		time.Sleep(time.Minute)
		if n := asked.Load(); n != 0 {
			t.Errorf("a blob on its way was asked for %d times", n)
		}
		a.fail(net.ErrClosed)
		b.fail(net.ErrClosed)
		time.Sleep(time.Minute)
	})
}
