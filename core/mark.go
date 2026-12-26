package core

import (
	"bufio"
	"context"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// SocketMark, when not 0, is the firewall mark put on every socket this program
// opens toward WhatsApp. A VPN that routes the whole machine into the tunnel
// uses it to send the tunnel's own traffic out the ordinary way instead of back
// into itself. Linux only; the process needs CAP_NET_ADMIN. Set it before Open.
var SocketMark int

// SocketControl, when set, is handed every socket this program opens toward the
// outside (WhatsApp, a call's media, the DNS tunnel) before the socket is used.
// The Android app sets it to tie those sockets to one network of the phone, so
// that the tunnel can run over mobile data while everything else is on Wi-Fi.
// Set it before the first session is opened.
var SocketControl func(fd int)

// socketControl returns what to do to each outward socket as it is created
// (see SocketMark and SocketControl), or nil if there is nothing to do.
func socketControl() func(network, address string, c syscall.RawConn) error {
	if SocketMark == 0 && SocketControl == nil {
		return nil
	}
	return func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			if SocketMark != 0 {
				serr = setSocketMark(fd, SocketMark)
			}
			if SocketControl != nil {
				SocketControl(int(fd))
			}
		}); err != nil {
			return err
		}
		return serr
	}
}

// waDialer makes this program's connections to WhatsApp. It resolves names
// itself, asking several places at once and taking the first answer, because
// the machine's configured DNS servers are not always reachable where this
// program is needed: a laptop set to a public or VPN provider's resolver, on a
// network that only lets WhatsApp through, can still ask the network's own
// resolver, which is usually its gateway (a phone's hotspot, a home router).
type waDialer struct {
	marked bool // VPN mode: sockets carry SocketMark, and so must DNS queries
}

func (w waDialer) dialer() *net.Dialer {
	d := &net.Dialer{Timeout: 30 * time.Second}
	d.Control = socketControl()
	return d
}

func (w waDialer) Dial(network, addr string) (net.Conn, error) {
	return w.DialContext(context.Background(), network, addr)
}

func (w waDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return w.dialer().DialContext(ctx, network, addr)
	}
	ips, err := w.lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	// ponytail: addresses are tried one after another, IPv4 first, not raced;
	// race them if a network with broken IPv4 ever makes this slow.
	slices.SortStableFunc(ips, func(a, b netip.Addr) int { return a.Unmap().BitLen() - b.Unmap().BitLen() })
	var conn net.Conn
	for _, ip := range ips {
		if conn, err = w.dialer().DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port)); err == nil {
			return conn, nil
		}
	}
	return nil, err
}

// lookup resolves host with whichever resolver answers first.
func (w waDialer) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	var resolvers []*net.Resolver
	servers := gateways()
	if w.marked {
		// The system resolver's own queries are not marked: with the VPN's
		// routes in place they would need the very tunnel being brought up.
		servers = append(upstreamDNS(), servers...)
	} else {
		resolvers = append(resolvers, net.DefaultResolver)
	}
	for _, server := range servers {
		resolvers = append(resolvers, &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				d := w.dialer()
				d.Timeout = 5 * time.Second
				return d.DialContext(ctx, network, net.JoinHostPort(server, "53"))
			},
		})
	}
	return firstAnswer(ctx, resolvers, host)
}

func firstAnswer(ctx context.Context, resolvers []*net.Resolver, host string) ([]netip.Addr, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stops the slower ones
	type answer struct {
		ips []netip.Addr
		err error
	}
	answers := make(chan answer, len(resolvers))
	for _, r := range resolvers {
		go func() {
			ips, err := r.LookupNetIP(ctx, "ip", host)
			answers <- answer{ips, err}
		}()
	}
	var first error
	for range resolvers {
		a := <-answers
		if a.err == nil && len(a.ips) > 0 {
			return a.ips, nil
		}
		if first == nil {
			first = a.err // the system resolver's, usually: the clearest to read
		}
	}
	return nil, first
}

// WatchNetwork tells the client when this machine moves to another network
// (another Wi-Fi, a cable plugged in, the same network back after a gap), so
// that it reconnects at once instead of finding the old path dead seconds
// later. It runs until ctx ends. Linux; where the kernel's routing table cannot
// be read it does nothing.
//
// ponytail: it looks once a second rather than listening for the kernel's
// notifications, which arrive in bursts and for much that is no change of
// network (this program's own VPN among it); looking is two small reads.
func (c *Client) WatchNetwork(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	current := network() // the network the client is, or will be, connected over
	seen, gone := current, false
	for {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
		now := network()
		switch {
		case now == "" || now != seen:
			// Gone, or still settling: a change counts once it has held for a
			// second, since a network coming up passes through several states.
		case now != current:
			current = now
			c.NetworkChanged()
		case gone:
			c.NetworkBack()
		}
		gone = now == "" || (gone && now != seen)
		seen = now
	}
}

// network describes the network this machine reaches the internet over: the
// interface of its default route, the gateway, and the machine's addresses
// there. "" when there is none.
func network() string {
	b, _ := os.ReadFile("/proc/net/route")
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] != "00000000" {
			continue
		}
		desc := f[0] + " via " + f[2]
		if ifc, err := net.InterfaceByName(f[0]); err == nil {
			if addrs, err := ifc.Addrs(); err == nil {
				for _, a := range addrs {
					// IPv4 only: IPv6 privacy addresses change by themselves.
					if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
						desc += " " + a.String()
					}
				}
			}
		}
		return desc
	}
	return ""
}

// gateways returns the IPv4 default gateways of this machine: where a network
// that hands out its own DNS server usually runs it.
func gateways() []string {
	b, _ := os.ReadFile("/proc/net/route") // absent or unreadable (Android): none
	return parseGateways(string(b))
}

func parseGateways(routes string) []string {
	const viaGateway = 0x2 // RTF_GATEWAY
	var out []string
	for _, line := range strings.Split(routes, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] != "00000000" {
			continue
		}
		gw, err1 := strconv.ParseUint(f[2], 16, 32)
		flags, err2 := strconv.ParseUint(f[3], 16, 16)
		if err1 != nil || err2 != nil || flags&viaGateway == 0 || gw == 0 {
			continue
		}
		// The kernel prints the address as the bytes sit in memory.
		ip := netip.AddrFrom4([4]byte{byte(gw), byte(gw >> 8), byte(gw >> 16), byte(gw >> 24)}).String()
		if !slices.Contains(out, ip) {
			out = append(out, ip)
		}
	}
	return out
}

// allDNS returns every DNS server this machine might reach: the ones it is
// configured with, a local forwarder included, and the network's gateways. The
// DNS tunnel tries them all and uses those that work.
func allDNS() []string {
	out := upstreamDNS()
	if b, err := os.ReadFile("/etc/resolv.conf"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "nameserver" {
				if ip, err := netip.ParseAddr(f[1]); err == nil && !ip.IsLinkLocalUnicast() {
					out = append(out, ip.String())
				}
			}
		}
	}
	out = append(out, gateways()...)
	slices.Sort(out)
	return slices.Compact(out)
}

// upstreamDNS returns the network's real DNS servers. A loopback entry is a
// local forwarder (systemd-resolved lists the real ones in its own file); public
// resolvers are the last resort.
func upstreamDNS() []string {
	for _, path := range []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"} {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		var servers []string
		for sc := bufio.NewScanner(f); sc.Scan(); {
			fields := strings.Fields(sc.Text())
			if len(fields) < 2 || fields[0] != "nameserver" {
				continue
			}
			if ip, err := netip.ParseAddr(fields[1]); err == nil && !ip.IsLoopback() {
				servers = append(servers, ip.String())
			}
		}
		f.Close()
		if len(servers) > 0 {
			return servers
		}
	}
	return []string{"1.1.1.1", "8.8.8.8"}
}

// UpstreamIP returns this device's address on the network it reaches the
// internet through, or nil if it has none. Nothing is sent to find it out.
func UpstreamIP() net.IP {
	d := net.Dialer{Control: socketControl()}
	c, err := d.Dial("udp4", "1.1.1.1:53")
	if err != nil {
		return nil
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP
}
