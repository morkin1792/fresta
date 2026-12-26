package meowcaller

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/crypto/selfsign"
	"github.com/pion/sctp"
	"github.com/purpshell/meowcaller/relay"
	"github.com/rs/zerolog"
)

// startRelay runs a relay that hands the RTP of each end to the other ends on it.
func startRelay(t *testing.T) uint16 {
	cert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		t.Fatal(err)
	}
	l, err := dtls.ListenWithOptions("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, dtls.WithCertificates(cert))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var mu sync.Mutex
	ends := map[*sctp.Stream]bool{}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				a, err := sctp.ServerWithOptions(sctp.WithNetConn(c), sctp.WithName("relay"))
				if err != nil {
					return
				}
				defer a.Close()
				st, err := a.OpenStream(0, sctp.PayloadTypeWebRTCBinary)
				if err != nil {
					return
				}
				mu.Lock()
				ends[st] = true
				mu.Unlock()
				defer func() {
					mu.Lock()
					delete(ends, st)
					mu.Unlock()
				}()
				b := make([]byte, 1500)
				for {
					n, err := st.Read(b)
					if err != nil {
						return
					}
					if relay.ClassifyRelayPacket(b[:n]) != relay.RelayPacketRtp {
						continue
					}
					mu.Lock()
					for other := range ends {
						if other != st {
							_, _ = other.Write(b[:n])
						}
					}
					mu.Unlock()
				}
			}()
		}
	}()
	return uint16(l.Addr().(*net.UDPAddr).Port)
}

// Both ends of a call are offered the same three relays. The caller's network lets
// all through but the one the answering side begins on.
func TestCallMeetsOnARelayThatWorks(t *testing.T) {
	dead, err := net.ListenPacket("udp", "127.0.0.1:0") // takes everything, answers nothing
	if err != nil {
		t.Fatal(err)
	}
	defer dead.Close()
	a, b, c := startRelay(t), startRelay(t), startRelay(t)
	list := func(ports ...uint16) *relayData {
		rd := &relayData{relayKeyASCII: []byte("a2V5"), relayTokens: [][]byte{[]byte("token")}}
		for i, p := range ports {
			rd.endpoints = append(rd.endpoints, relayEndpoint{
				relayName: string(rune('a' + i)), addresses: []relayAddress{{ipv4: "127.0.0.1", port: p}},
			})
		}
		return rd
	}
	blocked := uint16(dead.LocalAddr().(*net.UDPAddr).Port)
	for _, tc := range []struct {
		name    string
		caller  *relayData
		follows bool // the answering side is on all of them; else on the first alone, as up to 0.1.9
	}{
		{"both on all", list(blocked, b, c), true},
		{"answering side on one", list(a, b, c), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			e := &engine{c: &Client{log: zerolog.Nop()}}
			rd := list(a, b, c)
			rtp := append([]byte{0x90, 120}, make([]byte, 42)...)

			ch, _, err := e.connectAndAllocate(ctx, rd, &rd.endpoints[0], [9]uint32{})
			if err != nil {
				t.Fatal(err)
			}
			link, spares := newRelayLink(ch, &rd.endpoints[0]), &spareRelays{}
			defer link.Close()
			if tc.follows {
				spares = e.followCaller(ctx, rd, link, &groupRelayAllocateState{}, [9]uint32{})
			}
			go func() {
				for ctx.Err() == nil {
					_, _ = link.Send(rtp)
					spares.send(rtp)
					time.Sleep(20 * time.Millisecond)
				}
			}()
			got := make(chan struct{})
			go func() {
				buf := make([]byte, 1500)
				for {
					n, err := link.Recv(buf)
					if err != nil {
						return
					}
					if relay.ClassifyRelayPacket(buf[:n]) == relay.RelayPacketRtp {
						spares.settle()
						close(got)
						return
					}
				}
			}()

			r, err := e.findPeer(ctx, tc.caller, [9]uint32{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.ch.Close()
			go func() {
				for ctx.Err() == nil {
					_, _ = r.ch.Send(rtp)
					time.Sleep(20 * time.Millisecond)
				}
			}()
			select {
			case <-got:
			case <-ctx.Done():
				t.Fatalf("the caller is on relay %s, the answering side on %s", r.ep.relayName, link.Endpoint().relayName)
			}
			if at := link.Endpoint().relayName; at != r.ep.relayName {
				t.Fatalf("the caller is on relay %s, the answering side on %s", r.ep.relayName, at)
			}
			// What was under way when the others were closed aside, it goes on.
			buf := make([]byte, 1500)
			for range 50 {
				if _, err := r.ch.Recv(buf); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
