package core

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"fresta/dnstt/dns"
)

// Questions to a resolver over TCP. A mobile operator may let only some 15 KB of DNS
// answers a second through to a phone and drop the rest, but only over UDP. Over TCP
// nothing gets lost, and one answer can be thirteen times as large. Many networks block
// TCP to their resolver, though, and where UDP loses little it is as fast: so this is
// tried where UDP loses much.

const (
	dnsLossMuch  = 0.25 // of the questions
	dnsFew       = 100  // answers a second
	dnsTCPMost   = 16   // connections; a phone that shares its internet takes 20 for all together
	dnsWindowTCP = 27   // as dnsWindowPer: twice the packets that fill an answer
	dnsTCPLost   = 4 * time.Second
	dnsTCPTry    = 8 * time.Second
	dnsTCPAgain  = time.Hour
	dnsTCPQuiet  = 5 * time.Second // then a connection is closed, as others may need it
	dnsTCPTune   = `{"Cut":true,"TCPAnswer":16000}`
)

// dnsTCPKnown remembers by the resolver's address whether this worked.
var dnsTCPKnown sync.Map // string: dnsTCPSeen

type dnsTCPSeen struct {
	works bool
	at    time.Time
}

// useTCP goes over to TCP once UDP turns out to lose much, if the resolvers take it.
func (c *dnsPacketConn) useTCP(m mux) {
	var try []net.Addr
	known := false
	for _, a := range c.to {
		v, _ := dnsTCPKnown.Load(a.String())
		seen, _ := v.(dnsTCPSeen)
		if recent := time.Since(seen.at) < dnsTCPAgain; !recent || seen.works {
			try = append(try, a)
			known = known || recent
		}
	}
	if len(try) == 0 {
		return
	}
	var good []net.Addr
	for tries := 0; len(good) == 0; tries++ {
		if tries == 3 {
			return
		}
		if !known || tries > 0 {
			select {
			case <-c.lossy:
			case <-c.ctx.Done():
				return
			}
		}
		for _, a := range try {
			if c.takesTCP(a.String()) {
				good = append(good, a)
			}
		}
	}
	c.mu.Lock()
	for i := range c.ways {
		c.ways[i].most, c.ways[i].limit, c.ways[i].goal = 0, 0, 0
	}
	for _, a := range good {
		queries := make(chan []byte, dnsTCPMost)
		c.to, c.tcp = append(c.to, a), append(c.tcp, queries)
		c.ways = append(c.ways, dnsWay{most: dnsTCPMost, limit: dnsTCPMost, cost: dnsMaxAnswerDelay, lossy: c.lossy})
		for range dnsTCPMost {
			go c.tcpLoop(a.String(), queries)
		}
	}
	resize, lost := c.resize, c.lost
	c.mu.Unlock()
	resize(dnsTCPMost * dnsWindowTCP)
	// From here on the server answers over TCP only. Where the resolver cannot ask it that
	// way nothing gets through any more, not even a word to undo it: then the session ends,
	// and the next one stays with UDP.
	// The first reply may still come in the answer to an earlier question: the second counts.
	works := dnsTuneBy(m, dnsTCPTune) && dnsTuneBy(m, dnsTCPTune)
	if c.ctx.Err() != nil {
		return
	}
	for _, a := range good {
		dnsTCPKnown.Store(a.String(), dnsTCPSeen{works, time.Now()})
	}
	if !works {
		lost()
	}
}

// dnsTuneBy asks the server for the changes in what, and reports whether it made them.
func dnsTuneBy(m mux, what string) bool {
	st, err := m.Open()
	if err != nil {
		return false
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(dnsTCPTry))
	if writeHeader(st, kindTune, what) != nil {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(st, 1<<16))
	return err == nil && strings.Contains(string(b), `"Cut":true`)
}

// takesTCP reports whether a resolver answers over TCP.
func (c *dnsPacketConn) takesTCP(to string) bool {
	query, err := dnsWire(c.domain, 1, false)
	if err != nil {
		return false
	}
	conn, err := c.dialTCP(to)
	if err != nil {
		return false
	}
	defer conn.Close()
	b, err := dnsOverTCP(conn, query)
	if err != nil {
		return false
	}
	_, err = dns.MessageFromWireFormat(b) // whatever it says: the resolver may just be overloaded
	return err == nil
}

func (c *dnsPacketConn) dialTCP(to string) (net.Conn, error) {
	return (&net.Dialer{Timeout: dnsAskedLost, Control: socketControl()}).DialContext(c.ctx, "tcp", to)
}

// tcpLoop asks a resolver over one TCP connection, one question after the other.
func (c *dnsPacketConn) tcpLoop(to string, queries <-chan []byte) {
	var conn net.Conn
	end := func() {
		if conn != nil {
			conn.Close()
			conn = nil
		}
	}
	defer end()
	for {
		var quiet <-chan time.Time
		if conn != nil {
			quiet = time.After(dnsTCPQuiet)
		}
		var query []byte
		select {
		case query = <-queries:
		case <-quiet:
			end()
			continue
		case <-c.ctx.Done():
			return
		}
		for reused := true; reused; {
			var err error
			if reused = conn != nil; !reused {
				if conn, err = c.dialTCP(to); err != nil {
					conn = nil
					break
				}
			}
			answer, err := dnsOverTCP(conn, query)
			if err == nil {
				if !c.receive(answer) {
					return
				}
				break
			}
			end()
			if errors.Is(err, os.ErrDeadlineExceeded) {
				break
			} // else the resolver may have closed it meanwhile: once more on a new one
		}
	}
}

// dnsOverTCP asks one question on conn and returns the answer.
func dnsOverTCP(conn net.Conn, query []byte) ([]byte, error) {
	_ = conn.SetDeadline(time.Now().Add(dnsTCPLost))
	if _, err := conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(query))), query...)); err != nil {
		return nil, err
	}
	var size [2]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return nil, err
	}
	answer := make([]byte, binary.BigEndian.Uint16(size[:]))
	_, err := io.ReadFull(conn, answer)
	return answer, err
}
