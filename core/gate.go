package core

import (
	"net"
	"sync"
)

// yamuxGate is the connection under a yamux session on a slow line. yamux takes 64
// messages ahead of what the line carries, which there is a second or more, and the first
// bytes of a new page would wait behind those of a download. With the gate a stream that
// has sent much waits outside while a few are queued, and others go ahead of it.
type yamuxGate struct {
	net.Conn
	mu     sync.Mutex
	moved  *sync.Cond
	queued int // bytes of data yamux has taken and not yet written
	closed bool
}

const (
	gateFree   = 16 << 10 // what each stream may send without waiting
	gateQueue  = 4 << 10
	gateChunk  = 1000 // to a message, so that streams take turns
	yamuxHead  = 12   // the header of a yamux message; its second byte is the type,
	yamuxPiece = 0    // which this is for data
)

func newYamuxGate(conn net.Conn) *yamuxGate {
	g := &yamuxGate{Conn: conn}
	g.moved = sync.NewCond(&g.mu)
	return g
}

// Write is called by yamux with one whole message at a time.
func (g *yamuxGate) Write(p []byte) (int, error) {
	n, err := g.Conn.Write(p)
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(p) > yamuxHead && p[1] == yamuxPiece {
		g.queued -= len(p) - yamuxHead
	}
	g.closed = g.closed || err != nil
	g.moved.Broadcast()
	return n, err
}

// Close is called by yamux at the end of the session, whatever ended it.
func (g *yamuxGate) Close() error {
	g.mu.Lock()
	g.closed = true
	g.moved.Broadcast()
	g.mu.Unlock()
	return g.Conn.Close()
}

func (g *yamuxGate) wait() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for g.queued > gateQueue && !g.closed {
		g.moved.Wait()
	}
}

func (s *yamuxStream) Write(p []byte) (total int, err error) {
	if s.gate == nil {
		return s.Stream.Write(p)
	}
	for len(p) > 0 && err == nil {
		if s.sent > gateFree {
			s.gate.wait()
		}
		var n int
		n, err = s.Stream.Write(p[:min(len(p), gateChunk)])
		s.gate.mu.Lock()
		s.gate.queued += n // only now: until the other end reads, a stream may wait for long
		s.gate.mu.Unlock()
		s.sent += n
		total += n
		p = p[n:]
	}
	return total, err
}
