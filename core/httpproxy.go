package core

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"time"
)

// ServeHTTPProxy runs an HTTP proxy on l whose requests go through the tunnel.
// It is how other devices share the connection (a phone's hotspot clients, a
// LAN): they set this address as their proxy. Only clients with private
// addresses are served, since the listener may be reachable from outside.
func (c *Client) ServeHTTPProxy(ctx context.Context, l net.Listener) error {
	return c.ServeHTTPProxyFor(UseNobody, ctx, l)
}

// ServeHTTPProxyFor is ServeHTTPProxy whose use counts as that of app.
func (c *Client) ServeHTTPProxyFor(app int, ctx context.Context, l net.Listener) error {
	tr := &http.Transport{
		// ponytail: a connection kept open may serve another device's next request to the
		// same http:// site, and counts for the first; a transport per device if that matters.
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			remote, _ := ctx.Value(remoteKey{}).(string)
			return c.dialFor(deviceUser(app, remote), "tcp", addr)
		},
		DisableCompression: true, // pages pass as they are
	}
	defer tr.CloseIdleConnections()
	pages := &httputil.ReverseProxy{ // for http://; it sends on at once what a page sends bit by bit
		Transport:     tr,
		FlushInterval: -1,
		Rewrite:       func(r *httputil.ProxyRequest) { r.Out.URL.RawQuery = r.In.URL.RawQuery },
		ErrorLog:      log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "tunnel: "+err.Error(), http.StatusBadGateway)
		},
	}
	srv := &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ap, err := netip.ParseAddrPort(r.RemoteAddr); err != nil || !localSource(ap.Addr()) {
			http.Error(w, "not allowed", http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodConnect:
			proxyConnect(c, app, w, r)
		case !r.URL.IsAbs():
			http.Error(w, "this is a proxy", http.StatusBadRequest)
		default:
			pages.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), remoteKey{}, r.RemoteAddr)))
		}
	})}
	go func() { <-ctx.Done(); srv.Close() }()
	return srv.Serve(l)
}

// remoteKey is what a request's context has its client's address under.
type remoteKey struct{}

// localSource reports whether a proxy client is on this machine or a private
// network next to it: a hotspot, a home LAN. Carrier-shared and other odd
// ranges do not count.
func localSource(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// proxyConnect handles CONNECT: from here on the client talks to the
// destination directly through the tunnel (this is how HTTPS is proxied).
func proxyConnect(c *Client, app int, w http.ResponseWriter, r *http.Request) {
	st, err := c.dialFor(deviceUser(app, r.RemoteAddr), "tcp", r.Host)
	if err != nil {
		http.Error(w, "tunnel: "+err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		st.Close()
		http.Error(w, "cannot tunnel", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		st.Close()
		return
	}
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		conn.Close()
		st.Close()
		return
	}
	// Bytes the client sent right behind its CONNECT are already buffered.
	if n := rw.Reader.Buffered(); n > 0 {
		early := make([]byte, n)
		_, _ = io.ReadFull(rw.Reader, early)
		if _, err := st.Write(early); err != nil {
			conn.Close()
			st.Close()
			return
		}
	}
	pipe(conn, st)
}
