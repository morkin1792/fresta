package core

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"time"
)

// LocalOnly wraps a proxy's listener so that it serves only this machine and
// private networks next to it (a hotspot, a home LAN): the proxies have no
// password, and a listener on every interface may be reachable from outside.
func LocalOnly(l net.Listener) net.Listener { return localOnly{l} }

type localOnly struct{ net.Listener }

func (l localOnly) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if ap, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil && localSource(ap.Addr()) {
			return c, nil
		}
		c.Close()
	}
}

// acceptAgain reports whether a listener that failed with err is still good, out of file
// descriptors for a moment, say. It has waited a little then.
func acceptAgain(err error) bool {
	var temporary interface{ Temporary() bool }
	if !errors.As(err, &temporary) || !temporary.Temporary() {
		return false
	}
	time.Sleep(100 * time.Millisecond)
	return true
}

// ServeSOCKS runs a SOCKS5 proxy (CONNECT, no auth) on l whose connections go
// through the tunnel. There is no authentication: bind l to loopback, or wrap
// it in LocalOnly.
func (c *Client) ServeSOCKS(ctx context.Context, l net.Listener) error {
	return c.ServeSOCKSFor(UseNobody, ctx, l)
}

// ServeSOCKSFor is ServeSOCKS whose use counts as that of app.
func (c *Client) ServeSOCKSFor(app int, ctx context.Context, l net.Listener) error {
	go func() { <-ctx.Done(); l.Close() }()
	for {
		conn, err := l.Accept()
		if acceptAgain(err) {
			continue
		}
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
			addr, err := socksHandshake(conn)
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Time{})
			st, err := c.dialFor(deviceUser(app, conn.RemoteAddr().String()), "tcp", addr)
			if err != nil {
				_, _ = conn.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0}) // general failure
				return
			}
			if _, err := conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
				st.Close()
				return
			}
			pipe(conn, st)
		}()
	}
}

// socksHandshake reads a SOCKS5 greeting and CONNECT request and returns the
// requested "host:port".
func socksHandshake(rw io.ReadWriter) (string, error) {
	var b [262]byte
	if _, err := io.ReadFull(rw, b[:2]); err != nil || b[0] != 5 {
		return "", errors.New("not socks5")
	}
	if _, err := io.ReadFull(rw, b[:b[1]]); err != nil {
		return "", err
	}
	if _, err := rw.Write([]byte{5, 0}); err != nil { // no authentication
		return "", err
	}
	if _, err := io.ReadFull(rw, b[:4]); err != nil {
		return "", err
	}
	if b[0] != 5 || b[1] != 1 {
		_, _ = rw.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0}) // command not supported
		return "", errors.New("only CONNECT is supported")
	}
	var host string
	switch b[3] {
	case 1, 4:
		n := 4
		if b[3] == 4 {
			n = 16
		}
		if _, err := io.ReadFull(rw, b[:n]); err != nil {
			return "", err
		}
		host = net.IP(b[:n]).String()
	case 3:
		if _, err := io.ReadFull(rw, b[:1]); err != nil {
			return "", err
		}
		n := int(b[0])
		if _, err := io.ReadFull(rw, b[:n]); err != nil {
			return "", err
		}
		host = string(b[:n])
	default:
		return "", errors.New("bad address type")
	}
	if _, err := io.ReadFull(rw, b[:2]); err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(int(b[0])<<8|int(b[1]))), nil
}
