package core

import (
	"context"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	meowcaller "github.com/purpshell/meowcaller"
	"github.com/rs/zerolog"
)

// Every datagram travels as one H.264 "IDR" NAL unit: this header byte, then the
// payload verbatim. IDR keeps meowcaller's keyframe gates from holding it back.
const nalIDR = 0x65

// linkMTU is the datagram size the link carries. meowcaller splits a NAL unit
// above 800 bytes into fragments, so a full datagram costs two RTP packets.
const linkMTU = 1452

// unframe returns the datagram inside a received access unit
// (00 00 00 01, NAL header, payload).
func unframe(au []byte) ([]byte, bool) {
	if len(au) < 6 || au[0] != 0 || au[1] != 0 || au[2] != 0 || au[3] != 1 || au[4] != nalIDR {
		return nil, false
	}
	return au[5:], true
}

type linkAddr struct{}

func (linkAddr) Network() string { return "whatsapp" }
func (linkAddr) String() string  { return "call" }

// inbox is the receive side of a datagram link: a bounded queue (overflow is
// dropped, as on any datagram socket) with the read deadline net.PacketConn
// promises. QUIC relies on that deadline to stop its reader when it closes.
type inbox struct {
	ch   chan []byte
	done chan struct{}
	wake chan struct{}
	once sync.Once

	dmu      sync.Mutex
	deadline time.Time
}

func newInbox() *inbox {
	return &inbox{ch: make(chan []byte, 2048), done: make(chan struct{}), wake: make(chan struct{}, 1)}
}

func (q *inbox) push(p []byte) {
	select {
	case q.ch <- p:
	default:
	}
}

func (q *inbox) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		q.dmu.Lock()
		d := q.deadline
		q.dmu.Unlock()
		var expired <-chan time.Time
		if !d.IsZero() {
			if !time.Now().Before(d) {
				return 0, nil, os.ErrDeadlineExceeded
			}
			expired = time.After(time.Until(d))
		}
		select {
		case b := <-q.ch:
			return copy(p, b), linkAddr{}, nil
		case <-q.done:
			return 0, nil, net.ErrClosed
		case <-expired:
			return 0, nil, os.ErrDeadlineExceeded
		case <-q.wake: // deadline changed
		}
	}
}

func (q *inbox) SetReadDeadline(t time.Time) error {
	q.dmu.Lock()
	q.deadline = t
	q.dmu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

func (q *inbox) Close() error { q.once.Do(func() { close(q.done) }); return nil }

func (q *inbox) closed() bool {
	select {
	case <-q.done:
		return true
	default:
		return false
	}
}

func (*inbox) LocalAddr() net.Addr              { return linkAddr{} }
func (*inbox) SetDeadline(time.Time) error      { return nil }
func (*inbox) SetWriteDeadline(time.Time) error { return nil }

// callConn carries datagrams over a call's video stream. The call underneath can
// be replaced (attach) so the streams on top survive a dropped call.
type callConn struct {
	*inbox
	call atomic.Pointer[meowcaller.Call]

	mu   sync.Mutex
	buf  [1 + linkMTU]byte
	last time.Time

	txBytes, rxBytes atomic.Int64

	moved chan struct{} // signaled when the link moves onto another call
}

func newCallConn(call *meowcaller.Call) *callConn {
	c := &callConn{inbox: newInbox(), moved: make(chan struct{}, 1)}
	c.attach(call)
	return c
}

// attach moves the link onto call and returns the call it replaced, if any.
func (c *callConn) attach(call *meowcaller.Call) *meowcaller.Call {
	call.ReceiveVideo(meowcaller.VideoSinkFunc(func(au []byte) {
		if p, ok := unframe(au); ok {
			c.rxBytes.Add(int64(len(p)))
			c.push(p)
		}
	}))
	old := c.call.Swap(call)
	if old != nil {
		select {
		case c.moved <- struct{}{}:
		default:
		}
	}
	return old
}

func (c *callConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	if c.closed() {
		return 0, net.ErrClosed
	}
	if len(p) > linkMTU {
		return len(p), nil // oversized: dropped, like any datagram link would
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf[0] = nalIDR
	n := copy(c.buf[1:], p)
	// The RTP clock advances by real time between packets.
	now := time.Now()
	d := min(max(now.Sub(c.last), time.Millisecond), time.Second) // also bounds the first, with no predecessor
	c.last = now
	// A send error means video is not up yet or the call is ending; the reliable
	// layer above retransmits, so it is treated as loss.
	_ = c.call.Load().SendVideoWithDuration(c.buf[:1+n], d)
	c.txBytes.Add(int64(n))
	return len(p), nil
}

// logStats writes link and stream-layer figures to the debug log every two
// seconds until ctx ends.
func (c *callConn) logStats(ctx context.Context, log zerolog.Logger, m mux) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	var lastTx, lastRx int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.Done():
			return
		case <-t.C:
		}
		tx, rx := c.txBytes.Load(), c.rxBytes.Load()
		ev := log.Debug().
			Int64("tx_kbps", (tx-lastTx)*8/2000).
			Int64("rx_kbps", (rx-lastRx)*8/2000)
		if q, ok := m.(quicMux); ok {
			st := q.conn.ConnectionStats()
			ev = ev.Int64("rtt_ms", st.SmoothedRTT.Milliseconds()).
				Uint64("pkts_sent", st.PacketsSent).
				Uint64("pkts_lost", st.PacketsLost)
		}
		ev.Msg("link stats")
		lastTx, lastRx = tx, rx
	}
}
