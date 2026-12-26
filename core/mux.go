package core

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/quic-go"
	bbr "github.com/sagernet/sing-quic/congestion_meta2"
)

// mux is a session of multiplexed, reliable streams between client and server.
// The client opens streams; the server accepts them.
type mux interface {
	Open() (net.Conn, error)
	Accept() (net.Conn, error)
	Close() error
	Done() <-chan struct{}
}

// QUIC runs over the datagram link: it adds reliability, per-stream flow control
// and end-to-end congestion control (the relay may drop on the far hop, which the
// sender cannot see).
var quicConf = &quic.Config{
	HandshakeIdleTimeout:    15 * time.Second,
	MaxIdleTimeout:          30 * time.Second,
	KeepAlivePeriod:         3 * time.Second, // also the sign, for the client, that the path is alive
	InitialPacketSize:       linkMTU,
	DisablePathMTUDiscovery: true,
	// Windows bound memory, not speed: at 100 Mbps and a 300 ms round trip about
	// 4 MB is in flight. As much can wait behind a file (callfiles.go), and the window
	// of a stream that waits does not grow.
	InitialStreamReceiveWindow:     4 << 20,
	MaxStreamReceiveWindow:         16 << 20,
	InitialConnectionReceiveWindow: 16 << 20,
	MaxConnectionReceiveWindow:     32 << 20,
	MaxIncomingStreams:             4096,
}

// alpn is sent in the clear where QUIC or TLS runs outside WhatsApp (the DNS
// tunnel), so it is the common name of web traffic, not this program's own.
const alpn = "h3"

// alpnTCP is the same for TLS over TCP.
const alpnTCP = "h2"

// Congestion picks the QUIC congestion controller: "bbr" (default) measures
// delivery rate, so it ramps fast and does not mistake stray loss or delay jitter
// for congestion; "cubic" is the library's loss-based default.
var Congestion = "bbr"

func setCongestion(conn *quic.Conn) {
	if Congestion == "bbr" {
		conn.SetCongestionControl(bbr.NewBbrSenderWithProfile(conn.InitialPacketSize(), bbr.ProfileStandard))
	}
}

// QUIC requires TLS, but the link is already encrypted and authenticated end to
// end by the WhatsApp call keys, so the certificate is a throwaway and the client
// does not verify it.
var serverTLS = sync.OnceValue(func() *tls.Config {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().AddDate(10, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{alpn},
	}
})

type quicMux struct {
	tr   *quic.Transport // closed with the mux when set (client side)
	conn *quic.Conn
}

// dialQUIC is the client side of a link; it returns once the server answered.
func dialQUIC(ctx context.Context, pc net.PacketConn) (mux, error) {
	tr := &quic.Transport{Conn: pc}
	conn, err := tr.Dial(ctx, linkAddr{}, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{alpn}}, quicConf)
	if err != nil {
		tr.Close()
		return nil, err
	}
	setCongestion(conn)
	return quicMux{tr, conn}, nil
}

// quicListener is the server side of a link. It keeps accepting: a client that
// restarts opens a new QUIC connection over the same link.
type quicListener struct {
	tr *quic.Transport
	ln *quic.Listener
}

func listenQUIC(pc net.PacketConn) (*quicListener, error) {
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.Listen(serverTLS(), quicConf)
	if err != nil {
		tr.Close()
		return nil, err
	}
	return &quicListener{tr, ln}, nil
}

func (l *quicListener) Accept(ctx context.Context) (mux, error) {
	conn, err := l.ln.Accept(ctx)
	if err != nil {
		return nil, err
	}
	setCongestion(conn)
	return quicMux{conn: conn}, nil // the transport belongs to the listener
}

func (l *quicListener) Close() error {
	_ = l.ln.Close()
	return l.tr.Close()
}

func (m quicMux) Open() (net.Conn, error) {
	s, err := m.conn.OpenStream()
	if err != nil {
		return nil, err
	}
	return &quicStream{Stream: s}, nil
}

func (m quicMux) Accept() (net.Conn, error) {
	s, err := m.conn.AcceptStream(context.Background())
	if err != nil {
		return nil, err
	}
	return &quicStream{Stream: s}, nil
}

func (m quicMux) Close() error {
	err := m.conn.CloseWithError(0, "")
	if m.tr != nil {
		err = m.tr.Close()
	}
	return err
}

func (m quicMux) Done() <-chan struct{} { return m.conn.Context().Done() }

// quicStream makes a QUIC stream a net.Conn with TCP's close semantics. Close without
// CloseWrite before it breaks the stream off, so that the other end does not take
// what it got for all there was.
type quicStream struct {
	*quic.Stream
	sentFIN atomic.Bool
}

func (s *quicStream) CloseWrite() error {
	s.sentFIN.Store(true)
	return s.Stream.Close()
}

func (s *quicStream) Close() error {
	s.Stream.CancelRead(0)
	if !s.sentFIN.Load() {
		s.Stream.CancelWrite(0)
	}
	return nil
}
func (*quicStream) LocalAddr() net.Addr  { return linkAddr{} }
func (*quicStream) RemoteAddr() net.Addr { return linkAddr{} }
