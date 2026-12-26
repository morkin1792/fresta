//go:build unix

package core

import (
	"net"
	"net/netip"
	"strconv"

	"github.com/xjasonlyu/tun2socks/v2/core"
	"github.com/xjasonlyu/tun2socks/v2/core/adapter"
	"github.com/xjasonlyu/tun2socks/v2/core/device/fdbased"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// ServeTUN routes everything a TUN device carries through the tunnel: a
// userspace network stack terminates each TCP connection and UDP flow, and they
// travel as tunnel flows. fd is an open TUN file descriptor (Android's
// VpnService hands one over). ServeTUN owns fd from the moment it is called: the
// returned function stops the stack and closes it, and so does a failure here.
func (c *Client) ServeTUN(fd, mtu int) (stop func(), err error) {
	dev, err := fdbased.Open(strconv.Itoa(fd), uint32(mtu), 0)
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	st, err := core.CreateStack(&core.Config{LinkEndpoint: dev, TransportHandler: tunHandler{c}})
	if err != nil {
		dev.Close()
		return nil, err
	}
	return func() {
		st.Close()
		// Closing the stack leaves its reader and writers running. They have to be gone
		// before the file is closed: its number goes to the next one that is opened.
		for id := range st.NICInfo() {
			_ = st.RemoveNIC(id)
		}
		dev.Close()
	}, nil
}

type tunHandler struct{ c *Client }

// userOf asks which app has a connection. Not for each name lookup: the system
// does those, and there are many.
func (h tunHandler) userOf(network string, id stack.TransportEndpointID) User {
	if h.c.AppOf == nil {
		return User{App: UseNobody}
	}
	if network == "udp" && id.LocalPort == 53 {
		return User{App: UseNames}
	}
	from, _ := netip.AddrFromSlice(id.RemoteAddress.AsSlice())
	to, _ := netip.AddrFromSlice(id.LocalAddress.AsSlice())
	who := User{App: h.c.AppOf(network, netip.AddrPortFrom(from, id.RemotePort), netip.AddrPortFrom(to, id.LocalPort))}
	if who.App == UseShared {
		who.Device = from
	}
	return who
}

// The netstack's "local" address of a connection is where the app wanted to go.
func (h tunHandler) HandleTCP(conn adapter.TCPConn) {
	id := conn.ID()
	st, err := h.c.dialFor(h.userOf("tcp", id), "tcp", net.JoinHostPort(id.LocalAddress.String(), strconv.Itoa(int(id.LocalPort))))
	if err != nil {
		conn.Close()
		return
	}
	pipe(conn, st)
}

// HandleUDP must return at once: the network stack calls it from a goroutine
// that delivers the device's packets, and every flow that kept one would leave
// fewer of them, until nothing the device sends is read any more.
func (h tunHandler) HandleUDP(conn adapter.UDPConn) { go h.serveUDP(conn) }

func (h tunHandler) serveUDP(conn adapter.UDPConn) {
	defer conn.Close()
	id := conn.ID()
	if id.LocalPort == 443 {
		// QUIC inside the tunnel's reliable streams performs badly; refusing it
		// makes apps fall back to TCP at once.
		return
	}
	flow := flowClock{idle: udpIdle}
	if id.LocalPort == 53 {
		// A DNS query is one question and one answer from a port never used
		// again, and a phone asks many a second: do not keep each for a minute.
		flow.idle = dnsIdle
	}
	// The flow's stream is opened by the first datagram that has to travel.
	var st net.Conn
	defer func() {
		if st != nil {
			st.Close()
		}
	}()
	buf := make([]byte, 65535)
	for {
		n, err := flow.read(conn, func() (int, error) { return conn.Read(buf) })
		if err != nil {
			return
		}
		if id.LocalPort == 53 {
			// The tunnel carries IPv4 only, so "what is its IPv6 address?" is
			// answered here, with "none", instead of crossing the tunnel for
			// an answer nothing could use.
			if reply := noIPv6(buf[:n]); reply != nil {
				_, _ = conn.Write(reply)
				continue
			}
		}
		if st == nil {
			st, err = h.c.dialFor(h.userOf("udp", id), "udp", net.JoinHostPort(id.LocalAddress.String(), strconv.Itoa(int(id.LocalPort))))
			if err != nil {
				return
			}
			go func(st net.Conn) {
				defer conn.Close()
				buf := make([]byte, 65535)
				for {
					n, err := flow.read(st, func() (int, error) { return st.Read(buf) })
					if err != nil {
						return
					}
					if _, err := conn.Write(buf[:n]); err != nil {
						return
					}
				}
			}(st)
		}
		if _, err := st.Write(buf[:n]); err != nil {
			return
		}
	}
}

// noIPv6 returns the answer "this name has no IPv6 address" if q is a DNS query
// for one (a single AAAA question), and nil for anything else.
func noIPv6(q []byte) []byte {
	const header, aaaa, inet = 12, 28, 1
	if len(q) < header || q[2]&0xf8 != 0 || q[4] != 0 || q[5] != 1 { // a standard query with one question
		return nil
	}
	end := header
	for { // the name: length-prefixed labels up to an empty one
		if end >= len(q) || q[end] >= 64 {
			return nil
		}
		if q[end] == 0 {
			end++
			break
		}
		end += 1 + int(q[end])
	}
	if end+4 > len(q) || q[end] != 0 || q[end+1] != aaaa || q[end+2] != 0 || q[end+3] != inet {
		return nil
	}
	r := append([]byte(nil), q[:end+4]...) // the header and the question; no answers follow
	r[2] = 0x80 | q[2]&0x01                // a response, "recursion desired" as asked
	r[3] = 0x80                            // recursion available, no error
	clear(r[6:header])                     // no answer, authority or additional records
	return r
}
