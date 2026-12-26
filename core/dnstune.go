package core

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fresta/dnstt/dns"
	"fresta/dnstt/turbotunnel"

	kcp "github.com/xtaci/kcp-go/v5"
)

// A client can change how the server answers its own DNS questions, by a stream of
// kindTune with the changes as JSON. Every network's resolver has other limits, and this
// way they can be explored, and used, without a new server for each idea.
type dnsTune struct {
	Answer    int  // how large an answer may be, where the question allows it
	TCPAnswer int  // the same to a resolver that asks over TCP
	Cut       bool // say over UDP that the answer is too long, so that the resolver uses TCP
	Hold      int  // ms a question waits for something to answer it with
	Soonest   int  // ms before what is not confirmed is repeated, at least,
	Latest    int  // and at most; a little more than the shortest delay seen in between
	Reorder   int  // ms by which others can overtake a piece; one overtaken by more is repeated at once, and KCP's own repeats are left out; 0: neither
	Most      int  // times it is repeated
	First     bool // repeats go before new data, not only into answers that would be empty
	Copies    int  // so often each piece is repeated in any case,
	CopyAfter int  // so many ms after it went out
	Keep      int  // so many questions wait for data at a time, each up to Hold; 0: one, until the next comes
	Probes    int  // so many questions of tuneProbe are answered a second; 0 unless a client is measuring, since full answers could be aimed at others
	Same      bool // a question that comes again gets the answer it got: a resolver asks again when that was lost

	NoDelay, Interval, Resend, NoWindow int // as in KCP's SetNoDelay
	Window, Packet                      int // KCP's: how many packets are under way, and how large they are; 0 leaves it
}

var dnsTuneUsual = dnsTune{
	Answer: dnsBigAnswer, TCPAnswer: dnsBigAnswer, Hold: int(dnsMaxAnswerDelay / time.Millisecond),
	Soonest: int(dnsAgainSoonest / time.Millisecond), Latest: int(dnsAgainMax / time.Millisecond), Most: dnsAgainMost, Reorder: int(dnsAgainOvertaken / time.Millisecond),
	Interval: 10, Resend: 2, NoWindow: 1,
}

const (
	dnsTCPAnswer = 16 << 10
	dnsLook      = 50 * time.Millisecond // how often waiting questions are looked at for a repeat
	dnsOwnTag    = 1 << 27               // away from the numbers that a session's first packets in parts had
	dnsSameTime  = 5 * time.Second
	dnsSameMost  = 1024
)

// dnsSame remembers the latest answers by their questions.
type dnsSame struct {
	mu sync.Mutex
	by map[string]dnsSaid
}

type dnsSaid struct {
	at   time.Time
	data []byte
}

func (d *dnsSame) put(name dns.Name, data []byte, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.by) >= dnsSameMost {
		maps.DeleteFunc(d.by, func(_ string, s dnsSaid) bool { return now.Sub(s.at) > dnsSameTime })
	}
	if d.by == nil || len(d.by) >= dnsSameMost {
		d.by = map[string]dnsSaid{}
	}
	d.by[strings.ToLower(name.String())] = dnsSaid{now, slices.Clone(data)}
}

func (d *dnsSame) get(name dns.Name, now time.Time) []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.by[strings.ToLower(name.String())]; now.Sub(s.at) <= dnsSameTime {
		return s.data
	}
	return nil
}

func millis(n int) time.Duration { return time.Duration(n) * time.Millisecond }

// dnsSession is what the server keeps for a client that comes by DNS questions.
type dnsSession struct {
	again  dnsAgain
	conn   *kcp.UDPSession
	id     turbotunnel.ClientID
	probes dnsRate
	same   dnsSame
	start  func(chan *dnsRecord)           // begins to answer the questions of a channel
	own    atomic.Pointer[chan *dnsRecord] // where this client's questions go, nil: with all others'

	asked, tcp, cut, in, answers, empty, again2, probed atomic.Int64
}

// set changes the tuning by the JSON text what and returns the counts
// since the last call.
func (s *dnsSession) set(what string) string {
	t := *s.again.tuning()
	if what != "{}" {
		if err := json.Unmarshal([]byte(what), &t); err != nil {
			return "error: " + err.Error()
		}
		within := func(n *int, least, most int) { *n = min(max(*n, least), most) }
		within(&t.Answer, dnsSmallAnswer, 4096)
		within(&t.TCPAnswer, dnsSmallAnswer, dnsTCPAnswer)
		within(&t.Hold, 0, 3000)
		within(&t.Soonest, 20, 10000)
		within(&t.Latest, 20, 10000)
		within(&t.Most, 0, 50)
		within(&t.Reorder, 0, 5000)
		within(&t.Copies, 0, 4)
		within(&t.CopyAfter, 0, 5000)
		within(&t.Keep, 0, 200)
		within(&t.Probes, 0, 3000)
		within(&t.NoDelay, 0, 1)
		within(&t.Interval, 10, 100)
		within(&t.Resend, 0, 20)
		within(&t.NoWindow, 0, 1)
		s.conn.SetNoDelay(t.NoDelay, t.Interval, t.Resend, t.NoWindow)
		if t.Window > 0 {
			within(&t.Window, 4, turbotunnel.QueueSize/2)
			s.conn.SetWindowSize(t.Window, turbotunnel.QueueSize/2)
		}
		if t.Packet > 0 {
			within(&t.Packet, 100, dnsBigAnswer)
			s.conn.SetMtu(t.Packet)
		}
		s.again.tune.Store(&t)
		if t.Keep > 0 && s.start != nil { // others' questions would cut the wait short
			if own := make(chan *dnsRecord, 512); s.own.CompareAndSwap(nil, &own) {
				s.start(own)
			}
		}
	}
	b, _ := json.Marshal(map[string]any{
		"now": t, "asked": s.asked.Swap(0), "tcp": s.tcp.Swap(0), "cut": s.cut.Swap(0), "packets": s.in.Swap(0),
		"answers": s.answers.Swap(0), "empty": s.empty.Swap(0), "repeated": s.again2.Swap(0), "probes": s.probed.Swap(0),
	})
	return string(b)
}

// Tune changes how the server answers this client's DNS questions, see dnsTune, and
// returns the counts since the last call.
func (c *Client) Tune(what string) (string, error) {
	if what == "" {
		what = "{}" // a stream's header cannot be empty
	}
	st, err := c.Dial("tune", what)
	if err != nil {
		return "", err
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(20 * time.Second))
	b, err := io.ReadAll(io.LimitReader(st, 1<<16))
	return string(b), err
}

// tuneProbe answers pm-ID.N.anything: filled to the size N, with how many such questions
// have come so far in front, so that the client learns which way they got lost. Only for
// a session that is logged in, whose id nobody else knows.
func (d *dnsServer) tuneProbe(prefix [][]byte, size int) []byte {
	if len(prefix) < 3 {
		return nil
	}
	var id turbotunnel.ClientID
	if n, err := dnsBase32.Decode(id[:], upper(prefix[0][3:])); err != nil || n != len(id) {
		return nil
	}
	v, ok := d.again.Load(id)
	if !ok {
		return nil
	}
	s := v.(*dnsSession)
	if !d.peers.in(id) || !s.probes.allow(s.again.tuning().Probes) {
		return nil
	}
	want := 0
	for _, c := range prefix[1] {
		if c < '0' || c > '9' || want > dnsTCPAnswer {
			return nil
		}
		want = want*10 + int(c-'0')
	}
	b := make([]byte, max(4, min(want, dnsTCPAnswer, dnsAnswerCapacity(size))))
	binary.BigEndian.PutUint32(b, uint32(s.probed.Add(1)))
	return b
}

func upper(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			c -= 32
		}
		out[i] = c
	}
	return out
}

// dnsRate allows so many a second.
type dnsRate struct{ second, count atomic.Int64 }

func (r *dnsRate) allow(most int) bool {
	if now := time.Now().Unix(); r.second.Swap(now) != now {
		r.count.Store(0)
	}
	return r.count.Add(1) <= int64(most)
}

// only returns c, or a channel on which nothing comes.
func only(c <-chan []byte, yes bool) <-chan []byte {
	if yes {
		return c
	}
	return nil
}

// tcpAnswer sends answers to a resolver that asked over TCP.
type tcpAnswer struct {
	net.PacketConn // nil: only WriteTo is used
	c              net.Conn
}

func (t tcpAnswer) WriteTo(p []byte, _ net.Addr) (int, error) {
	// One goroutine answers all clients, and must not wait for a resolver that does not read.
	_ = t.c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	n, err := t.c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(p))), p...))
	if err != nil {
		t.c.Close()
	}
	return n, err
}

const (
	dnsTCPConns = 256
	dnsTCPIdle  = 15 * time.Second
)

// serveTCP answers resolvers that ask over TCP.
func (d *dnsServer) serveTCP(l net.Listener) {
	places := make(chan struct{}, dnsTCPConns)
	for {
		c, err := l.Accept()
		if acceptAgain(err) {
			continue
		}
		if err != nil {
			return
		}
		select {
		case places <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func() {
			defer func() { c.Close(); <-places }()
			for {
				_ = c.SetReadDeadline(time.Now().Add(dnsTCPIdle))
				var head [2]byte
				if _, err := io.ReadFull(c, head[:]); err != nil {
					return
				}
				p := make([]byte, min(int(binary.BigEndian.Uint16(head[:])), 1024))
				if int(binary.BigEndian.Uint16(head[:])) > len(p) {
					return
				}
				if _, err := io.ReadFull(c, p); err != nil || !d.handle(p, c.RemoteAddr(), tcpAnswer{c: c}) {
					return
				}
			}
		}()
	}
}
