package core

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// webServer runs the TCP side of the HTTPS way and returns its address and an access code.
func webServer(t *testing.T) (addr string, target *dnsTarget) {
	path := filepath.Join(t.TempDir(), "server.json")
	cfg := &ServerConfig{}
	if err := cfg.SetupDNS("t.example.com", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	code, err := testClient(cfg, "ana")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	sv, err := NewServer(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() { _ = (&dnsServer{adm: sv.adm}).acceptTCP(l, cfg.DNS) }()
	target, _ = parseDNSCode(code)
	return l.Addr().String(), target
}

func ping(t *testing.T, m mux) {
	t.Helper()
	st, err := m.Open()
	if err == nil {
		_ = st.SetDeadline(time.Now().Add(5 * time.Second))
		err = writeHeader(st, kindSpeed, "ping")
	}
	if err == nil {
		_, err = st.Write([]byte{1})
	}
	if err == nil {
		_, err = io.ReadFull(st, make([]byte, 1))
	}
	if err != nil {
		t.Fatal("the session carries nothing: ", err)
	}
}

func TestWebLogin(t *testing.T) {
	addr, target := webServer(t)
	m, err := dnsDialTCP(t.Context(), target, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ping(t, m)

	wrong := *target
	wrong.token = make([]byte, dnsTokenLen)
	if _, err := dnsDialTCP(t.Context(), &wrong, addr); !errors.Is(err, ErrDNSDenied) {
		t.Errorf("a wrong token: %v", err)
	}
	wrong = *target
	wrong.pin = make([]byte, dnsPinLen)
	if _, err := dnsDialTCP(t.Context(), &wrong, addr); !errors.Is(err, errNotTheServer) {
		t.Errorf("another server: %v", err)
	}

	// Clients up to 0.1.8 still get in.
	old := func(conn net.Conn, target *dnsTarget) (mux, error) {
		m, err := dnsStack(conn, func(c net.Conn) *tls.Conn { return tls.Client(c, target.clientTLS(alpnTCP)) }, true)
		if err != nil {
			return nil, err
		}
		return dnsLoginBy(t.Context(), m, target.token)
	}
	if m, err = dnsDialTCPBy(t.Context(), target, addr, old); err != nil {
		t.Fatal("an older client: ", err)
	}
	defer m.Close()
	ping(t, m)
}

// A server up to 0.1.8 has only a certificate that browsers do not take.
func TestWebOldServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.json")
	cfg := &ServerConfig{}
	if err := cfg.SetupDNS("", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	code, _ := testClient(cfg, "ana")
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	sv, err := NewServer(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				m, err := dnsStack(conn, func(c net.Conn) *tls.Conn { return tls.Server(c, cfg.DNS.serverTLS()) }, false)
				if err != nil {
					conn.Close()
					return
				}
				(&dnsServer{adm: sv.adm}).serve(m, "", "", directLoginTime, nil, func() {}, nil)
			}()
		}
	}()
	target, _ := parseDNSCode(code)
	m, err := dnsDialTCP(t.Context(), target, l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ping(t, m)
}

// Everybody else finds a website, and the client begins as a browser does.
func TestWebLook(t *testing.T) {
	addr, target := webServer(t)
	for _, h2 := range []bool{true, false} {
		tr := &http.Transport{
			ForceAttemptHTTP2: h2, TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
			},
		}
		c := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		for path, want := range map[string]int{"/": 200, "/admin": 404} {
			r, err := c.Get("https://t.example.com" + path)
			if err != nil {
				t.Fatalf("h2=%v %s: %v", h2, path, err)
			}
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if r.StatusCode != want || (r.ProtoMajor == 2) != h2 || !strings.Contains(string(b), "<title>") {
				t.Errorf("h2=%v %s: %s %s %q", h2, path, r.Proto, r.Status, b)
			}
			if cn := r.TLS.PeerCertificates[0].Subject.CommonName; cn != "t.example.com" {
				t.Errorf("the certificate is for %q", cn)
			}
		}
		tr.CloseIdleConnections()
	}

	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	hello := make(chan *tls.ClientHelloInfo, 2)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = tls.Server(conn, &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			hello <- h
			return nil, errors.New("seen enough")
		}}).Handshake()
	}()
	if m, err := dnsDialTCP(t.Context(), target, l.Addr().String()); err == nil {
		m.Close()
		t.Error("logged in to nobody")
	}
	h := <-hello
	if h.ServerName != "t.example.com" || !slices.Equal(h.SupportedProtos, []string{"h2", "http/1.1"}) ||
		slices.Contains(h.SignatureSchemes, tls.Ed25519) || len(h.CipherSuites) < 10 {
		t.Errorf("no browser begins like this: %+v", h)
	}
}
