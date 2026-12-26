package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"
)

// mediaHost is WhatsApp's media servers for tests: a store behind a line of its own.
type mediaHost struct {
	mu    sync.Mutex
	files map[uint32][]byte
	ups   int
	line  time.Time // when what is on the line now is through
	mbps  float64
	wait  time.Duration
	up    error                // refuses uploads
	down  func(n uint32) error // may refuse a download
}

func (h *mediaHost) carry(ctx context.Context, n int) error {
	h.mu.Lock()
	if now := time.Now(); h.line.Before(now) {
		h.line = now
	}
	h.line = h.line.Add(time.Duration(float64(n) * 8 / h.mbps / 1e6 * float64(time.Second)))
	at := h.line.Add(h.wait)
	h.mu.Unlock()
	select {
	case <-time.After(time.Until(at)):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *mediaHost) upload(ctx context.Context, data []byte) ([]byte, error) {
	select {
	case <-time.After(h.wait): // the server's own line is no limit
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ups++
	if h.up != nil {
		return nil, h.up
	}
	h.files[uint32(h.ups)] = data
	return binary.BigEndian.AppendUint32(nil, uint32(h.ups)), nil
}

func (h *mediaHost) download(ctx context.Context, place []byte) ([]byte, error) {
	n := binary.BigEndian.Uint32(place)
	h.mu.Lock()
	data := h.files[n]
	h.mu.Unlock()
	if h.down != nil {
		if err := h.down(n); err != nil {
			return nil, err
		}
	}
	return data, h.carry(ctx, len(data))
}

// fileCall is a call of 8 Mbps between a client and a server that have h.
func fileCall(t *testing.T, h *mediaHost) (*Client, *admin, mux) {
	t.Helper()
	h.files = map[uint32][]byte{}
	cm, sm := emuMux(t, 8, 0.001, 40*time.Millisecond)
	a, _ := testServer(t)
	a.upload = h.upload
	go serveMux(sm, a, visitor{who: "+5511900000", how: howCall, phone: "5511900000"}, always(rankOwner))
	c := NewClient(nil, "")
	c.download = h.download
	c.mode.Store(ModeCall)
	c.setMux(cm, nil)
	go c.openFiles(cm)
	for end := time.Now().Add(5 * time.Second); c.files.Load() == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the server does not offer files")
		}
	}
	return c, a, sm
}

// flowPair is one flow as the server and the client have it, without a destination, which
// the server would refuse on this machine.
func flowPair(t *testing.T, c *Client, s *fileSender) (server, client net.Conn) {
	t.Helper()
	// The server's side of the stream never reads a header: it is given to the test.
	a, b := net.Pipe()
	r := c.files.Load()
	f := r.newFlow(b)
	return s.newFlow(a, f.n), f
}

func senderOf(t *testing.T, a *admin) *fileSender {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for cs := range a.sessions {
		if s := cs.files.Load(); s != nil {
			return s
		}
	}
	t.Fatal("no session with files")
	return nil
}

func settled(t *testing.T, s *fileSender) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		files, moving := len(s.files), s.moving
		s.mu.Unlock()
		if files == 0 && moving == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("left behind: %d files, %d under way", files, moving)
		}
	}
}

func TestFilesSpeed(t *testing.T) {
	h := &mediaHost{mbps: 16, wait: 150 * time.Millisecond}
	c, a, _ := fileCall(t, h)
	st, err := c.Dial("speed", speedFiles+"0")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	best, _ := rates(st, 3*time.Second)
	st.Close()
	t.Logf("%.1f Mbps by a call of 8 and files of 16, %d uploads", best*8/1e6, h.ups)
	if best*8/1e6 < 16 {
		t.Error("hardly faster")
	}
	settled(t, senderOf(t, a))
}

// Every byte arrives once and in order, whatever becomes of the files.
func TestFilesWhole(t *testing.T) {
	defer func(off, slow time.Duration) { fileOff, fileSlow = off, slow }(fileOff, fileSlow)
	fileSlow = time.Second
	for name, h := range map[string]*mediaHost{
		"all well":     {},
		"no uploads":   {up: errors.New("no")},
		"no downloads": {down: func(uint32) error { return errors.New("no") }},
		"slow":         {mbps: 3},
		"some fail": {down: func(n uint32) error {
			if n%3 == 0 {
				return errors.New("no")
			}
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			if h.wait = 20 * time.Millisecond; h.mbps == 0 {
				h.mbps = 200
			}
			c, a, _ := fileCall(t, h)
			s := senderOf(t, a)
			s.proven = true
			fileOff = 200 * time.Millisecond
			if name == "slow" {
				s.size, fileOff = fileMin, time.Minute
			}
			server, client := flowPair(t, c, s)
			want := make([]byte, 24<<20)
			_, _ = rand.Read(want)
			go func() {
				for p := range slices.Chunk(want, 32<<10) {
					time.Sleep(time.Millisecond)
					if _, err := server.Write(p); err != nil {
						t.Error(err)
					}
				}
				_ = server.(*fileFlow).CloseWrite()
			}()
			got, err := io.ReadAll(client)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("%d of %d bytes, same %v, %v", len(got), len(want), bytes.Equal(got, want), err)
			}
			client.Close()
			settled(t, s)
			if name == "slow" && h.ups > fileMoving {
				t.Errorf("%d uploads although they are slow", h.ups)
			}
			if least := map[string]int{"all well": 5, "some fail": 5}[name]; h.ups < max(least, 1) {
				t.Errorf("%d uploads", h.ups)
			}
		})
	}
}

// A client that has had enough leaves nothing behind, and one that does not read holds
// nobody else up.
func TestFilesLeft(t *testing.T) {
	h := &mediaHost{mbps: 100, wait: 20 * time.Millisecond}
	c, a, _ := fileCall(t, h)
	s := senderOf(t, a)
	left, err := c.Dial("speed", speedFiles+"0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(io.Discard, left, 5<<20); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // nobody reads
	other, err := c.Dial("speed", speedFiles+"8000000")
	if err != nil {
		t.Fatal(err)
	}
	_ = other.SetDeadline(time.Now().Add(20 * time.Second))
	if n, err := io.Copy(io.Discard, other); n != 8000000 || err != nil {
		t.Errorf("beside it %d bytes, %v", n, err)
	}
	other.Close()
	left.Close()
	settled(t, s)
}

// A flow that is used now and then has no files, and nothing in it waits.
func TestFilesNotForSmall(t *testing.T) {
	h := &mediaHost{mbps: 100, wait: 20 * time.Millisecond}
	c, a, _ := fileCall(t, h)
	server, client := flowPair(t, c, senderOf(t, a))
	buf := make([]byte, 1<<20)
	for range 6 {
		time.Sleep(filePause + 50*time.Millisecond)
		go func() { _, _ = server.Write(buf) }()
		start := time.Now()
		if _, err := io.ReadFull(client, make([]byte, len(buf))); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > filePause {
			t.Errorf("it took %v", d)
		}
	}
	if h.ups != 0 {
		t.Errorf("%d uploads", h.ups)
	}
	// The end of a long one does not wait for a piece to get full.
	go func() { _, _ = io.Copy(struct{ io.Writer }{server}, bytes.NewReader(make([]byte, 10<<20+7))) }()
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(client, make([]byte, 10<<20+7)); err != nil {
		t.Error(err)
	}
}

// A download that an app has paused, with a lot waiting behind a file, does not hold up others.
func TestFilesPaused(t *testing.T) {
	s := newFileSender(nil, new(fileCount), nil)
	paused := s.newFlow(nil, 1)
	s.place(paused, nil)
	paused.plain = fileBehind + 1
	a, b := net.Pipe()
	defer b.Close()
	go func() { _, _ = s.newFlow(a, 2).Write([]byte("hello")) }()
	_ = b.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(b, make([]byte, 10)); err != nil {
		t.Error(err)
	}
}

func TestFilesHourly(t *testing.T) {
	c := new(fileCount)
	n := 0
	for range fileHourly + 50 {
		if c.more() {
			n++
		}
	}
	if n != fileHourly && n != fileHourly+50 { // the hour may have changed in between
		t.Errorf("%d files", n)
	}
	c.hour--
	if !c.more() {
		t.Error("none in the next hour")
	}
}

// A server that cannot do it is asked once and used as before.
func TestFilesOldServer(t *testing.T) {
	cm, sm := emuMux(t, 50, 0, 5*time.Millisecond)
	a, _ := testServer(t)
	go serveMux(sm, a, visitor{who: "maria", how: howCall}, always(rankGuest))
	c := NewClient(nil, "")
	c.download = func(context.Context, []byte) ([]byte, error) { return nil, errors.New("no") }
	c.setMux(cm, nil)
	c.openFiles(cm)
	if c.files.Load() != nil {
		t.Error("files with a server that has none")
	}
	if st, err := c.Dial("speed", "down:1000"); err != nil {
		t.Error(err)
	} else if b, err := io.ReadAll(st); len(b) != 1000 || err != nil {
		t.Errorf("%d bytes, %v", len(b), err)
	}
}
