package core

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// A relay that answers by UDP is used that way. One that is silent there is
// reached by TCP, which gets the first datagram again; the sender notices nothing.
func TestRelaySockFallsBackToTCP(t *testing.T) {
	for _, udpWorks := range []bool{true, false} {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		u, err := net.ListenPacket("udp4", l.Addr().String())
		if err != nil {
			t.Skip("no UDP port of the same number:", err)
		}
		defer u.Close()
		go func() { // the relay by UDP
			b := make([]byte, 2000)
			for {
				n, from, err := u.ReadFrom(b)
				if err != nil {
					return
				}
				if udpWorks {
					u.WriteTo(append([]byte("udp "), b[:n]...), from)
				}
			}
		}()
		go func() { // and by TCP
			c, err := l.Accept()
			if err != nil {
				return
			}
			for {
				var h [2]byte
				if _, err := io.ReadFull(c, h[:]); err != nil {
					return
				}
				b := make([]byte, binary.BigEndian.Uint16(h[:]))
				if _, err := io.ReadFull(c, b); err != nil {
					return
				}
				b = append([]byte("tcp "), b...)
				c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(b))), b...))
			}
		}()
		s, err := newRelaySock(u.LocalAddr(), zerolog.Nop())
		if err != nil {
			t.Fatal(err)
		}
		way := "tcp "
		if udpWorks {
			way = "udp "
		}
		guard := time.AfterFunc(10*time.Second, func() { s.Close() })
		b := make([]byte, 2000)
		for _, p := range []string{"one", "two"} {
			if _, err := s.WriteTo([]byte(p), u.LocalAddr()); err != nil {
				t.Fatal(err)
			}
			if n, _, err := s.ReadFrom(b); err != nil || string(b[:n]) != way+p {
				t.Fatalf("udpWorks=%v: got %q, %v", udpWorks, b[:n], err)
			}
		}
		guard.Stop()
		done := make(chan error, 1)
		go func() { _, _, err := s.ReadFrom(b); done <- err }()
		time.Sleep(50 * time.Millisecond)
		s.Close()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("a read after Close brought something")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Close leaves the reader waiting")
		}
	}
}
