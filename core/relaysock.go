package core

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog"
)

// relayUDPHead is how long a call relay may leave the first datagram without an
// answer before TCP is tried.
const relayUDPHead = 2 * time.Second

// relaySock carries the datagrams of one call to its relay: by UDP or, on a
// network that does not let those through, by a TCP connection to the same port,
// each datagram after its length in two bytes (RFC 4571). The first of the two
// that brings something back is used until the call ends.
type relaySock struct {
	udp   net.PacketConn
	relay net.Addr
	log   zerolog.Logger

	way  atomic.Int32 // 0 = not known yet, or one of the two below
	stop context.CancelFunc
	ctx  context.Context

	mu    sync.Mutex // guards first, and writes to tcp
	first []byte     // the first datagram, for the TCP connection to begin with
	tcp   net.Conn   // set before way becomes wayTCP
	r     *bufio.Reader
}

const (
	wayUDP = 1
	wayTCP = 2
)

func newRelaySock(relay net.Addr, log zerolog.Logger) (*relaySock, error) {
	lc := net.ListenConfig{Control: socketControl()}
	udp, err := lc.ListenPacket(context.Background(), "udp", ":0")
	if err != nil {
		return nil, err
	}
	s := &relaySock{udp: udp, relay: relay, log: log}
	s.ctx, s.stop = context.WithCancel(context.Background())
	return s, nil
}

// tryTCP connects by TCP unless UDP brings an answer first.
func (s *relaySock) tryTCP() {
	select {
	case <-time.After(relayUDPHead):
	case <-s.ctx.Done():
		return
	}
	if s.way.Load() != 0 {
		return
	}
	mark := socketControl()
	d := net.Dialer{Timeout: 10 * time.Second, Control: func(network, address string, c syscall.RawConn) error {
		// Full-sized segments get lost on lines that carry a little less than usual
		// (another VPN, some mobile networks), and the relay takes seconds to notice.
		_ = c.Control(func(fd uintptr) { smallSegments(fd); tuneTCP(fd) })
		if mark == nil {
			return nil
		}
		return mark(network, address, c)
	}}
	c, err := d.DialContext(s.ctx, "tcp", s.relay.String())
	if err != nil {
		s.log.Warn().Err(err).Stringer("addr", s.relay).Msg("the call relay does not answer by UDP, nor by TCP")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tcp, s.r = c, bufio.NewReaderSize(c, 64<<10)
	if !s.way.CompareAndSwap(0, wayTCP) || s.ctx.Err() != nil { // in this order, or Close may miss it
		c.Close()
		return
	}
	s.log.Info().Stringer("addr", s.relay).Msg("the call relay does not answer by UDP; using TCP")
	s.udp.Close() // wakes the reader, which goes on with TCP
	_ = s.send(s.first)
}

// send writes one datagram to the TCP connection. The caller holds mu.
func (s *relaySock) send(p []byte) error {
	b := binary.BigEndian.AppendUint16(make([]byte, 0, 2+len(p)), uint16(len(p)))
	_, err := s.tcp.Write(append(b, p...))
	return err
}

func (s *relaySock) WriteTo(p []byte, to net.Addr) (int, error) {
	switch s.way.Load() {
	case wayUDP:
		return s.udp.WriteTo(p, to)
	case wayTCP:
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(p), s.send(p)
	}
	s.mu.Lock()
	if s.first == nil {
		s.first = append([]byte{}, p...)
		go s.tryTCP()
	}
	s.mu.Unlock()
	// A refusal here is one more way of not letting UDP through: TCP is on its way.
	_, _ = s.udp.WriteTo(p, to)
	return len(p), nil
}

func (s *relaySock) ReadFrom(p []byte) (int, net.Addr, error) {
	for s.way.Load() != wayTCP {
		n, from, err := s.udp.ReadFrom(p)
		if err == nil && !s.way.CompareAndSwap(0, wayUDP) && s.way.Load() == wayTCP {
			break // too late
		}
		if err == nil || s.way.Load() != wayTCP {
			return n, from, err
		}
	}
	var head [2]byte
	if _, err := io.ReadFull(s.r, head[:]); err != nil {
		return 0, nil, err
	}
	size := int(binary.BigEndian.Uint16(head[:]))
	n, err := io.ReadFull(s.r, p[:min(size, len(p))])
	if err == nil && size > n { // longer than the reader takes: the rest is lost, as with UDP
		_, err = s.r.Discard(size - n)
	}
	return n, s.relay, err
}

// conn is the socket in use.
func (s *relaySock) conn() interface {
	SetDeadline(time.Time) error
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
	LocalAddr() net.Addr
} {
	if s.way.Load() == wayTCP {
		return s.tcp
	}
	return s.udp
}

func (s *relaySock) SetDeadline(t time.Time) error      { return s.conn().SetDeadline(t) }
func (s *relaySock) SetReadDeadline(t time.Time) error  { return s.conn().SetReadDeadline(t) }
func (s *relaySock) SetWriteDeadline(t time.Time) error { return s.conn().SetWriteDeadline(t) }
func (s *relaySock) LocalAddr() net.Addr                { return s.conn().LocalAddr() }

func (s *relaySock) Close() error {
	s.stop()
	err := s.udp.Close()
	if s.way.Load() == wayTCP {
		err = s.tcp.Close()
	}
	return err
}
