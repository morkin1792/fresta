package core

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// A stream starts with a header naming the flow: kind, then a length-prefixed
// "host:port". TCP streams then carry the byte stream; UDP streams carry
// datagrams, each prefixed with its 2-byte length.
const (
	kindTCP    = 'T'
	kindUDP    = 'U'
	kindSpeed  = 'S' // speed test against the server itself: "ping", "down" or "up"
	kindManage = 'M' // the clients, for admins: "list", "add NAME" and others, see Client.Manage
	kindHello  = 'H' // who the client is by the other way in, see names.go
	kindJoin   = 'J' // a device asks for a key of its own, with a joinRequest, see keys.go
	kindTune   = 'N' // how the server answers a client's DNS questions, see dnstune.go
	kindFiles  = 'F' // the client can have files beside the call, see callfiles.go
	kindAuth   = 'K' // DNS tunnel: the client's access token, the first stream of a session

	kindWebAuth = 'W' // the same over TCP, but the token only signs the session, see webToken
)

func writeHeader(w io.Writer, kind byte, addr string) error {
	if len(addr) > 300 {
		return errors.New("address too long")
	}
	b := append([]byte{kind, byte(len(addr) >> 8), byte(len(addr))}, addr...)
	_, err := w.Write(b)
	return err
}

func readHeader(r io.Reader) (kind byte, addr string, err error) {
	var h [3]byte
	if _, err = io.ReadFull(r, h[:]); err != nil {
		return 0, "", err
	}
	n := int(binary.BigEndian.Uint16(h[1:]))
	if n == 0 || n > 300 {
		return 0, "", errors.New("bad stream header")
	}
	b := make([]byte, n)
	if _, err = io.ReadFull(r, b); err != nil {
		return 0, "", err
	}
	return h[0], string(b), nil
}

// publicDest reports whether a tunnel client may reach ip. The server dials on
// its clients' behalf, so anything local to the server's own network is refused.
func publicDest(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	for _, p := range reservedNets {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// "This network", shared address space, protocol assignments, benchmarking,
// reserved, Azure's internal service address; then IPv6 forms that carry an IPv4
// address inside (NAT64, the old compatible form, 6to4, Teredo), which could
// name a refused one, and the old site-local addresses.
var reservedNets = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("::/96"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("fec0::/10"),
}

// ownAddr reports whether ip is one of this machine's addresses. Its public
// address reaches local services over loopback, past any external firewall.
func ownAddr(ip netip.Addr) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true // it cannot be ruled out
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if own, ok := netip.AddrFromSlice(n.IP); ok && own.Unmap() == ip.Unmap() {
				return true
			}
		}
	}
	return false
}

// outbound returns the dialer for a tunnel client's flows. The check runs on the
// resolved address, so a hostname that points at a private address is refused
// too. The server's own addresses are refused to guests, who would reach its
// services from inside the firewall; an admin may use them, to administer the
// machine over ssh, say. Loopback stays closed to all: what listens there counts
// on nobody else getting in.
func outbound(who rank) *net.Dialer {
	return &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			// Linux ignores the zone in "2001:db8::1%eth0", so it must not hide the address.
			ap = netip.AddrPortFrom(ap.Addr().WithZone(""), ap.Port())
			ok := err == nil && publicDest(ap.Addr())
			if err == nil && ownAddr(ap.Addr()) {
				ok = who >= rankAdmin && !ap.Addr().Unmap().IsLoopback()
			}
			if !ok {
				return fmt.Errorf("destination %s not allowed", address)
			}
			return nil
		},
	}
}

// serveStream handles one client flow on the server; cs is nil if adm is. may is asked
// when the client has said what it wants, which can be later.
func serveStream(st net.Conn, adm *admin, cs *clientSession, may func() rank) {
	defer st.Close()
	_ = st.SetReadDeadline(time.Now().Add(15 * time.Second))
	kind, addr, err := readHeader(st)
	if err != nil {
		return
	}
	_ = st.SetReadDeadline(time.Time{})
	if adm != nil && (kind == kindTCP || kind == kindTCP+fileKind || kind == kindUDP) && !adm.waitSeat(cs) {
		return
	}
	if kind == kindTCP+fileKind || kind == kindSpeed+fileKind {
		m, ok := st.(*metered)
		num, rest, _ := strings.Cut(addr, " ")
		n, err := strconv.ParseUint(num, 10, 32)
		if !ok || err != nil || cs.files.Load() == nil {
			return
		}
		m.Conn = cs.files.Load().newFlow(m.Conn, uint32(n)) // under the count, which takes in the files too
		kind, addr = kind-fileKind, rest
	}
	switch kind {
	case kindFiles:
		if adm == nil || adm.upload == nil || cs.how != howCall {
			return
		}
		s := newFileSender(st, &adm.uploads, adm.upload)
		cs.files.Store(s)
		s.serve()
	case kindTCP:
		c, err := outbound(may()).Dial("tcp", addr)
		if err != nil {
			return // closing the stream is the client's connect failure
		}
		pipe(st, c)
	case kindUDP:
		c, err := outbound(may()).Dial("udp", addr)
		if err != nil {
			return
		}
		pipeUDP(st, c)
	case kindSpeed:
		serveSpeed(st, addr)
	case kindManage:
		if adm == nil {
			return
		}
		_ = st.SetDeadline(time.Now().Add(30 * time.Second))
		what, name, _ := strings.Cut(addr, " ")
		by := adm.callerOf(cs, may())
		if what == "list" && name == ListOnly {
			by.on = cs
		}
		_ = json.NewEncoder(st).Encode(adm.manage(what, name, by))
		finish(st)
	case kindTune:
		if cs != nil && cs.tune != nil {
			_ = st.SetDeadline(time.Now().Add(30 * time.Second))
			_, _ = io.WriteString(st, cs.tune(addr))
			finish(st)
		}
	case kindHello:
		if adm == nil {
			return
		}
		_ = st.SetDeadline(time.Now().Add(30 * time.Second))
		_ = json.NewEncoder(st).Encode(adm.hello(cs, addr))
		finish(st)
	case kindJoin:
		if adm == nil {
			return
		}
		_ = st.SetDeadline(time.Now().Add(30 * time.Second))
		adm.answerJoin(st, "", cs, addr)
	}
}

// pipe copies both ways and passes half-closes through, so a peer that shuts
// down its sending side still receives the rest of the reply.
func pipe(a, b net.Conn) {
	done := make(chan struct{})
	go func() {
		relayHalf(a, b)
		close(done)
	}()
	relayHalf(b, a)
	<-done
	a.Close()
	b.Close()
}

// relayHalf copies src to dst. A clean end of src half-closes dst so the reply
// still flows; a failure tears both down so the other direction ends too.
func relayHalf(dst, src net.Conn) {
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		src.Close()
		return
	}
	closeWrite(dst)
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

const (
	udpIdle = 60 * time.Second
	dnsIdle = 10 * time.Second
)

// pipeUDP relays datagrams between a stream (length-prefixed) and a UDP socket
// until either side fails or the flow is idle.
func pipeUDP(st net.Conn, c net.Conn) {
	defer c.Close()
	flow := flowClock{idle: udpIdle}
	go func() {
		defer st.Close()
		defer closeWrite(st) // what was sent just before still arrives
		buf := make([]byte, 2+65535)
		for {
			n, err := flow.read(c, func() (int, error) { return c.Read(buf[2:]) })
			if err != nil {
				return
			}
			binary.BigEndian.PutUint16(buf, uint16(n))
			if _, err := st.Write(buf[:2+n]); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 65535)
	for {
		n, err := flow.read(st, func() (int, error) { return readDatagram(st, buf) })
		if err != nil {
			return
		}
		if _, err := c.Write(buf[:n]); err != nil {
			return
		}
	}
}

// ServeUDP forwards datagrams that arrive on l through the tunnel to target
// ("host:port") and hands the answers back to whoever sent them, until ctx
// ends. It is how a VPN app that speaks WireGuard, and so knows no proxies,
// travels inside the tunnel: its server's address is replaced by l's. What
// arrives while the tunnel is down is dropped, as any network would.
func (c *Client) ServeUDP(ctx context.Context, l net.PacketConn, target string) error {
	var mu sync.Mutex
	flows := map[string]net.Conn{} // by the sender's address
	drop := func(from string, st net.Conn) {
		st.Close()
		mu.Lock()
		if flows[from] == st {
			delete(flows, from)
		}
		mu.Unlock()
	}
	defer context.AfterFunc(ctx, func() { l.Close() })()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, st := range flows {
			st.Close()
		}
	}()
	buf := make([]byte, 65535)
	for {
		n, addr, err := l.ReadFrom(buf)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				continue // a complaint about an earlier answer, not the end of the socket
			}
			return err
		}
		from := addr.String()
		mu.Lock()
		st := flows[from]
		mu.Unlock()
		if st == nil {
			if st, err = c.dialFor(User{App: UseOtherVPN}, "udp", target); err != nil {
				continue
			}
			mu.Lock()
			flows[from] = st
			mu.Unlock()
			go func() {
				defer drop(from, st)
				buf := make([]byte, 65535)
				for {
					n, err := st.Read(buf)
					if err != nil {
						return // the tunnel dropped, or the flow was idle: the next datagram opens another
					}
					_, _ = l.WriteTo(buf[:n], addr)
				}
			}()
		}
		if _, err := st.Write(buf[:n]); err != nil {
			drop(from, st)
		}
	}
}

// flowClock times out a UDP flow only when both directions have been quiet, so
// a one-way stream is not cut while it is still flowing.
type flowClock struct {
	idle time.Duration
	last atomic.Int64
}

// read runs one blocking read on c under the idle deadline.
func (f *flowClock) read(c net.Conn, read func() (int, error)) (int, error) {
	for {
		_ = c.SetReadDeadline(time.Now().Add(f.idle))
		n, err := read()
		if err == nil {
			f.last.Store(time.Now().UnixNano())
			return n, nil
		}
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() || time.Since(time.Unix(0, f.last.Load())) >= f.idle {
			return n, err
		}
	}
}

// readDatagram reads one datagram after its length. One that is longer than buf is cut
// off, as by a UDP socket. A deadline that passes in the middle of one is no longer an
// idle flow that can be read on: what comes next would be taken for a length.
func readDatagram(r io.Reader, buf []byte) (int, error) {
	var l [2]byte
	if n, err := io.ReadFull(r, l[:]); err != nil {
		if n > 0 {
			err = io.ErrUnexpectedEOF
		}
		return 0, err
	}
	size := int(binary.BigEndian.Uint16(l[:]))
	n := min(size, len(buf))
	if _, err := io.ReadFull(r, buf[:n]); err != nil {
		return 0, io.ErrUnexpectedEOF
	}
	if _, err := io.CopyN(io.Discard, r, int64(size-n)); err != nil {
		return 0, io.ErrUnexpectedEOF
	}
	return n, nil
}
