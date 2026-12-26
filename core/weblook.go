package core

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/libp2p/go-yamux/v5"
	utls "github.com/metacubex/utls"
	"golang.org/x/net/http2"
)

// HTTPS over TCP, made to look like what it is named after. Networks that look for
// tunnels go by how a connection begins, by the certificate, and by what the server
// says when they connect to it themselves. So the client begins as the Chrome
// browser does, and the server is a small website to everyone who does not log in.
// All of it is over once the session stands: nothing is slower for it.
//
// Chrome does not take Ed25519 certificates, which the pinned one is, so there is
// a second certificate here that proves nothing. Instead each side signs the TLS
// session itself: the client with its access token, the server with the key of the
// pinned certificate. A signature is worth nothing in another session, so nobody
// in the middle can use it.

const (
	webLabel     = "fresta session"
	webPage      = "<!doctype html>\n<html lang=\"en\"><head><meta charset=\"utf-8\"><title>Welcome</title></head>\n<body><h1>Welcome</h1><p>This site is under construction.</p></body></html>\n"
	webVisitTime = 20 * time.Second // for a visitor of the website
)

// errOldServer means the server (up to 0.1.8) has only the pinned certificate.
var errOldServer = errors.New("the server does not take this kind of connection")

// webDial connects by TLS as a browser would and logs in. conn is closed on failure.
func webDial(conn net.Conn, t *dnsTarget) (mux, error) {
	host := t.ip
	if host == "" {
		host = t.domain.String()
	}
	conf := &utls.Config{ServerName: host, InsecureSkipVerify: true}
	tc := utls.UClient(conn, conf, utls.HelloChrome_Auto)
	_ = conn.SetDeadline(time.Now().Add(directLoginTime))
	m, err := func() (mux, error) {
		if err := tc.Handshake(); err != nil {
			if strings.Contains(err.Error(), "handshake failure") {
				err = errOldServer
			}
			return nil, err
		}
		// Chrome's beginning turns on renegotiation, with which there is no session to
		// sign. TLS 1.3 does not have it anyway.
		conf.Renegotiation = utls.RenegotiateNever
		cs := tc.ConnectionState()
		if cs.Version != tls.VersionTLS13 {
			return nil, errNotTheServer
		}
		session, err := cs.ExportKeyingMaterial(webLabel, nil, 32)
		if err != nil {
			return nil, err
		}
		y, err := yamux.Client(tc, dnsYamuxConf(conn), nil)
		if err != nil {
			return nil, err
		}
		if err := webLogin(yamuxMux{y: y}, session, t); err != nil {
			y.Close()
			return nil, err
		}
		return yamuxMux{y: y}, nil
	}()
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return m, nil
}

// webToken is what a client shows instead of its access token (hex).
func webToken(token string, session []byte) string {
	h := hmac.New(sha256.New, []byte(token))
	h.Write([]byte("client"))
	h.Write(session)
	return hex.EncodeToString(h.Sum(nil))
}

// webLogin logs in and makes sure of the server, in one round trip.
func webLogin(m mux, session []byte, t *dnsTarget) error {
	st, err := m.Open()
	if err != nil {
		return err
	}
	defer st.Close()
	// Of a length that says nothing: the server ignores what follows the header.
	var hello bytes.Buffer
	if err := writeHeader(&hello, kindWebAuth, webToken(hex.EncodeToString(t.token), session)); err != nil {
		return err
	}
	pad, err := rand.Int(rand.Reader, big.NewInt(900))
	if err != nil {
		return err
	}
	hello.Write(make([]byte, 100+pad.Int64()))
	if _, err := st.Write(hello.Bytes()); err != nil {
		return err
	}
	var h [3]byte // the verdict, and the length of the certificate
	if _, err := io.ReadFull(st, h[:1]); err != nil {
		return err
	}
	if h[0] != 1 {
		return ErrDNSDenied
	}
	if _, err := io.ReadFull(st, h[1:]); err != nil {
		return err
	}
	proof := make([]byte, int(binary.BigEndian.Uint16(h[1:]))+ed25519.SignatureSize)
	if _, err := io.ReadFull(st, proof); err != nil {
		return err
	}
	der, sig := proof[:len(proof)-ed25519.SignatureSize], proof[len(proof)-ed25519.SignatureSize:]
	cert, err := x509.ParseCertificate(der)
	if err == nil {
		key, ok := cert.PublicKey.(ed25519.PublicKey)
		if ok && bytes.Equal(dnsPin(der), t.pin) && ed25519.Verify(key, webSigned(session), sig) {
			return nil
		}
	}
	return errNotTheServer
}

func webSigned(session []byte) []byte { return append([]byte("fresta server"), session...) }

// webProof is the server's side of it: its pinned certificate and a signature.
func (d *DNSConfig) webProof(session []byte) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(d.Cert)))
	b = append(b, d.Cert...)
	return append(b, ed25519.Sign(ed25519.NewKeyFromSeed(d.Key), webSigned(session))...)
}

// webTLS is the server's side of TLS over TCP: the pinned certificate for clients
// up to 0.1.8, which are known by how they begin, and another for everybody else.
func (d *DNSConfig) webTLS() (*tls.Config, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: d.Host()},
		NotBefore: now.AddDate(0, 0, -1), NotAfter: now.AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip, err := netip.ParseAddr(d.Host()); err == nil {
		tmpl.IPAddresses = []net.IP{ip.AsSlice()}
	} else {
		tmpl.DNSNames = []string{d.Host()}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	site := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	c := d.serverTLS()
	pinned := &c.Certificates[0]
	c.Certificates = nil
	c.MinVersion = tls.VersionTLS12
	c.NextProtos = []string{alpnTCP, "http/1.1"}
	c.GetCertificate = func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if slices.Contains(h.SignatureSchemes, tls.Ed25519) && slices.Equal(h.SupportedProtos, []string{alpnTCP}) &&
			slices.Equal(h.SupportedVersions, []uint16{tls.VersionTLS13}) {
			return pinned, nil
		}
		return site, nil
	}
	return c, nil
}

// webConn is a connection of which the first bytes were read already.
type webConn struct {
	*tls.Conn
	first []byte
}

func (c *webConn) Read(p []byte) (int, error) {
	if len(c.first) > 0 {
		n := copy(p, c.first)
		c.first = c.first[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}

// webAccept is the server's side of a connection up to its session: nil if it was
// a visitor's, who has been shown the website. session is what the two sides sign.
func webAccept(conn net.Conn, conf *tls.Config) (m mux, session []byte, err error) {
	tc := tls.Server(conn, conf)
	_ = conn.SetDeadline(time.Now().Add(directLoginTime))
	if err := tc.Handshake(); err != nil {
		return nil, nil, err
	}
	first := make([]byte, 4096)
	n, err := tc.Read(first)
	if err != nil {
		return nil, nil, err
	}
	c := &webConn{tc, first[:n]}
	cs := tc.ConnectionState()
	if first[0] != 0 || cs.Version != tls.VersionTLS13 { // a session begins with yamux's version, 0
		webVisit(c, cs.NegotiatedProtocol)
		return nil, nil, nil
	}
	if session, err = cs.ExportKeyingMaterial(webLabel, nil, 32); err != nil {
		return nil, nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	mem := &muxMemory{}
	y, err := yamux.Server(c, dnsYamuxConf(conn), mem.stream)
	if err != nil {
		return nil, nil, err
	}
	return yamuxMux{y: y, mem: mem}, session, nil
}

// webVisit shows the website to whoever asks for it.
func webVisit(c net.Conn, proto string) {
	over := time.AfterFunc(webVisitTime, func() { c.Close() })
	defer over.Stop()
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path != "/" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<!doctype html>\n<title>Not found</title>\n<h1>Not found</h1>\n")
			return
		}
		_, _ = io.WriteString(w, webPage)
	})
	if proto == alpnTCP {
		s := &http2.Server{MaxConcurrentStreams: 8, MaxUploadBufferPerConnection: 64 << 10, MaxUploadBufferPerStream: 16 << 10, IdleTimeout: webVisitTime}
		s.ServeConn(c, &http2.ServeConnOpts{Handler: page, BaseConfig: &http.Server{MaxHeaderBytes: 16 << 10}})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &webOnce{conn: c, done: ctx}
	s := &http.Server{Handler: page, MaxHeaderBytes: 16 << 10, ConnState: func(_ net.Conn, st http.ConnState) {
		if st == http.StateClosed || st == http.StateHijacked {
			cancel()
		}
	}}
	_ = s.Serve(l)
}

// webOnce is a listener with one connection to give, for as long as that lives.
type webOnce struct {
	conn net.Conn
	done context.Context
}

func (l *webOnce) Accept() (net.Conn, error) {
	if c := l.conn; c != nil {
		l.conn = nil
		return c, nil
	}
	<-l.done.Done()
	return nil, net.ErrClosed
}
func (l *webOnce) Close() error   { return nil }
func (l *webOnce) Addr() net.Addr { return linkAddr{} }
