package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/libp2p/go-yamux/v5"
	"github.com/sagernet/quic-go"
	"github.com/xtaci/kcp-go/v5"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/publicsuffix"

	"fresta/dnstt/dns"
	"fresta/dnstt/turbotunnel"
)

// The way to the server with an access code: straight to it where the network
// allows that, and through DNS where it lets nothing else out. In the latter case
// the server is the authoritative name server of a domain; what a client sends
// travels in the names it asks about, and what it receives in the answers. The
// encoding of packets into queries and answers is dnstt's (see dnstt/README);
// on top of it run KCP (a reliable stream), TLS (pinned to the server's
// certificate), and the same stream multiplexing as the WhatsApp message link.
//
// A client uses the best of six levels the network allows. The first two are
// ModeHTTPS, the others ModeDNS; a server without a domain offers only the first
// three:
//
//	direct       QUIC straight to the server, on UDP port 443
//	tcp          TLS straight to the server, on TCP port 443
//	port53       QUIC straight to the server, on UDP port 53
//	direct-dns   DNS queries sent straight to the server
//	resolver     DNS queries through the network's own resolver, large answers
//	small        the same with answers of at most 512 bytes, for resolvers
//	             that pass nothing bigger
const (
	LevelDirect    = "direct"
	LevelTCP       = "tcp"
	LevelPort53    = "port53"
	LevelDirectDNS = "direct-dns"
	LevelResolver  = "resolver"
	LevelSmall     = "small"
)

const (
	dnsBigAsk      = 1232 // the size today's resolvers agree to carry over UDP
	dnsBigAnswer   = 1200 // what the server fills of it: some resolvers add a little
	dnsSmallAnswer = 512  // what DNS guarantees without extensions

	// From dnstt: random bytes in every query keep resolvers from answering
	// out of their cache; a query that carries no data is a poll, the client's
	// way of giving the server something to answer.
	dnsPadding       = 3
	dnsPollPadding   = 8
	dnsInitPollDelay = 500 * time.Millisecond
	dnsMaxPollDelay  = 10 * time.Second
	dnsPollAfter     = 5 * time.Second // so long after the last data dnsInitPollDelay goes on
	dnsResponseTTL   = 60
	// How long a query may wait at the server for something to answer. Resolvers ask
	// again after 0.8 s (BIND), and then take the server for one that cannot send
	// large answers, for minutes.
	dnsMaxAnswerDelay  = 400 * time.Millisecond
	dnsSessionIdle     = 2 * time.Minute
	dnsProbeTimeout    = 1500 * time.Millisecond
	dnsHandshakeBudget = 25 * time.Second
	dnsHeadStart       = 2 * time.Second // what is left to the ways straight to the server once the resolver's works

	directPort      = "443"
	directTimeout   = 6 * time.Second // for all the ways straight to the server together
	directHeadStart = time.Second     // how long each of them has before the next is tried beside it
)

var dnsBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// ---- access codes ---------------------------------------------------------

// DNSConfig is the server's setup for clients with an access code.
type DNSConfig struct {
	Domain string `json:"domain"` // the delegated zone, like t.example.com; "" = no DNS tunnel, only direct connections
	IP     string `json:"ip"`     // the server's public address, for clients that can reach it directly
	Cert   []byte `json:"cert"`   // the server's certificate (DER); clients pin it
	Key    []byte `json:"key"`    // its Ed25519 seed
	// Users are the names of the clients that came by an access code. With each is the
	// access token (hex) of the code it had before 0.1.35, for all its devices, or "" if
	// it has none (any more): devices have keys now, see ServerConfig.Keys.
	Users map[string]string `json:"users,omitempty"`
	// Admins are the names of those who may reach the server machine
	// itself, to administer it over ssh, and let other people in and out.
	Admins []string `json:"admins,omitempty"`
}

const dnsTokenLen, dnsPinLen = 10, 10

func dnsPin(cert []byte) []byte {
	sum := sha256.Sum256(cert)
	return sum[:dnsPinLen]
}

// SetupDNS turns access codes on, or changes the domain or public address. Without
// a domain clients can only connect straight to ip. The certificate survives.
func (c *ServerConfig) SetupDNS(domain, ip string) error {
	domain = strings.ToLower(strings.Trim(strings.TrimSpace(domain), "."))
	if ip != "" {
		if addr, err := netip.ParseAddr(ip); err != nil || !addr.Is4() {
			return fmt.Errorf("%q is not an IPv4 address", ip)
		}
	}
	if domain != "" {
		if err := checkDNSDomain(domain); err != nil {
			return err
		}
	} else if ip == "" {
		return errors.New("the server needs a domain name or its public IPv4 address")
	}
	if c.DNS == nil {
		c.DNS = &DNSConfig{}
	}
	c.DNS.Domain, c.DNS.IP = domain, ip
	if len(c.DNS.Cert) == 0 {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: c.DNS.Host()},
			NotBefore: time.Unix(0, 0), NotAfter: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		if c.DNS.Cert, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key); err != nil {
			return err
		}
		c.DNS.Key = key.Seed()
	}
	return nil
}

// checkDNSDomain says what is wrong with domain as the name of a DNS tunnel.
func checkDNSDomain(domain string) error {
	name, err := dns.ParseName(domain)
	if err != nil || strings.Trim(domain, "abcdefghijklmnopqrstuvwxyz0123456789-.") != "" {
		return fmt.Errorf("%q is not a domain name. Type just the name, like t.example.com", domain)
	}
	// The public suffix list knows that example.com.br is a whole domain and
	// not a subdomain of com.br.
	if own, err := publicsuffix.EffectiveTLDPlusOne(domain); err != nil || own == domain {
		return fmt.Errorf("%s will not do: the tunnel needs a subdomain of a domain you own, like t.example.com", domain)
	}
	if dnsNameCapacity(name)-8-1-dnsPadding-1 < 80 {
		return fmt.Errorf("%s is too long a name: it leaves no room for data in a query", domain)
	}
	return nil
}

// NSName is the name the domain's NS record points at, and that needs an A
// record with the server's address: for t.example.com it is ns-t.example.com. It
// never travels with the tunnel's data, so its length does not matter.
func (d *DNSConfig) NSName() string {
	first, rest, _ := strings.Cut(d.Domain, ".")
	return "ns-" + first + "." + rest
}

// Registered is the domain the owner bought, whose DNS settings get the two
// records: example.com for t.example.com, and also for t.vpn.example.com.
func (d *DNSConfig) Registered() string {
	own, err := publicsuffix.EffectiveTLDPlusOne(d.Domain)
	if err != nil {
		_, own, _ = strings.Cut(d.Domain, ".")
	}
	return own
}

// IsAdmin reports whether the client called name is an admin.
func (c *ServerConfig) IsAdmin(name string) bool {
	if number, ok := strings.CutPrefix(name, "+"); ok {
		return number == c.Own || slices.Contains(c.Admins, number)
	}
	return c.DNS != nil && slices.Contains(c.DNS.Admins, name)
}

// SetAdmin makes who has an access code an admin, or no longer one. It reports
// whether there is such a person.
func (c *ServerConfig) SetAdmin(name string, on bool) bool {
	if !c.known(name) {
		return false
	}
	c.DNS.Admins = slices.DeleteFunc(c.DNS.Admins, func(other string) bool { return other == name })
	if on {
		c.DNS.Admins = append(c.DNS.Admins, name)
	}
	return true
}

// AddDNSUser makes a client of that name, unless there is one. NewCode lets its first
// device in.
func (c *ServerConfig) AddDNSUser(name string) error {
	name = strings.TrimSpace(name)
	if c.DNS == nil {
		return errors.New("access codes are not set up yet")
	}
	// Some come from afar, and end up on the owner's screen. One without a letter could
	// be taken for a phone number.
	odd := func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_.", r)
	}
	if !strings.ContainsFunc(name, unicode.IsLetter) || strings.ContainsFunc(name, odd) || len(name) > 32 {
		return errors.New("a name is one short word, like: maria")
	}
	if c.DNS.Users == nil {
		c.DNS.Users = map[string]string{}
	}
	if !c.known(name) {
		c.DNS.Users[name] = ""
	}
	return nil
}

// codeOf returns an access code: everything a client needs, in one line to copy. It is
// the domain (or the server's address, without one), then the access token and the
// fingerprint of the server's certificate. One that only works once has a check sum more, so
// that a client knows it, and one from before there were such codes refuses it at once. It
// is long enough that such a code cannot pass for a key when its end was not copied.
func (c *ServerConfig) codeOf(token string, once bool) string {
	raw, _ := hex.DecodeString(token)
	raw = append(raw, dnsPin(c.DNS.Cert)...)
	if once {
		raw = append(raw, onceMark(raw)...)
	}
	return c.DNS.Host() + "/" + strings.ToLower(dnsBase32.EncodeToString(raw))
}

const onceMarkLen = 5

func onceMark(raw []byte) []byte {
	sum := sha256.Sum256(append([]byte("fresta once "), raw...))
	return sum[:onceMarkLen]
}

// Host is what access codes call the server: its domain, or its address.
func (d *DNSConfig) Host() string {
	if d.Domain != "" {
		return d.Domain
	}
	return d.IP
}

// dnsTarget is a parsed access code.
type dnsTarget struct {
	domain     dns.Name // nil for a server without a domain,
	ip         string   // which is given by its address
	token, pin []byte
	once       bool // the token is only good to join with, see askJoin
}

// FindDNSCode returns the access code in a text, which can be the whole message that
// it came in, or "" if there is none.
func FindDNSCode(text string) string {
	for _, word := range strings.Fields(text) {
		if CheckDNSCode(word) == nil {
			return word
		}
	}
	return ""
}

func parseDNSCode(code string) (*dnsTarget, error) {
	bad := errors.New("that is not an access code; it looks like t.example.com/abcd2345… or 203.0.113.7/abcd2345…, copied whole from the server")
	domain, secret, ok := strings.Cut(strings.TrimSpace(code), "/")
	if !ok {
		return nil, bad
	}
	t := &dnsTarget{}
	if addr, err := netip.ParseAddr(domain); err == nil && addr.Is4() {
		t.ip = domain
	} else if t.domain, err = dns.ParseName(strings.ToLower(strings.Trim(domain, "."))); err != nil || len(t.domain) < 2 {
		return nil, bad
	}
	raw, err := dnsBase32.DecodeString(strings.ToUpper(secret))
	if len(secret) != dnsBase32.EncodedLen(len(raw)) { // it says nothing about odd ends
		return nil, bad
	}
	const whole = dnsTokenLen + dnsPinLen
	if t.once = len(raw) == whole+onceMarkLen && bytes.Equal(raw[whole:], onceMark(raw[:whole:whole])); err != nil || len(raw) != whole && !t.once {
		return nil, bad
	}
	t.token, t.pin = raw[:dnsTokenLen], raw[dnsTokenLen:whole]
	return t, nil
}

// CheckDNSCode reports whether code is a well-formed access code.
func CheckDNSCode(code string) error {
	_, err := parseDNSCode(code)
	return err
}

// IsOnceCode reports whether code is an access code that works once, and not a device's key.
func IsOnceCode(code string) bool {
	t, err := parseDNSCode(code)
	return err == nil && t.once
}

var errNotTheServer = errors.New("this is not the server the access code is for")

// clientTLS is for a session of the given protocol: alpn, or alpnTCP.
func (t *dnsTarget) clientTLS(proto string) *tls.Config {
	host := t.ip
	if host == "" {
		host = t.domain.String()
	}
	return &tls.Config{
		ServerName:         host, // left out by crypto/tls when it is an address
		InsecureSkipVerify: true, // the certificate is checked against the pin instead
		NextProtos:         []string{proto},
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(certs [][]byte, _ [][]*x509.Certificate) error {
			if len(certs) == 0 || !bytes.Equal(dnsPin(certs[0]), t.pin) {
				return errNotTheServer
			}
			return nil
		},
	}
}

func (d *DNSConfig) serverTLS() *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{d.Cert}, PrivateKey: ed25519.NewKeyFromSeed(d.Key)}},
		NextProtos:   []string{alpn, alpnTCP},
		MinVersion:   tls.VersionTLS13,
	}
}

// ---- sizes ----------------------------------------------------------------

// dnsNameCapacity is how many bytes of data fit in a query's name under domain.
func dnsNameCapacity(domain dns.Name) int {
	capacity := 255 - 1 // the limit on a name, less its terminating empty label
	for _, label := range domain {
		capacity -= len(label) + 1
	}
	capacity = capacity * 63 / 64 // a length byte per label of up to 63
	return capacity * 5 / 8       // base32
}

var dnsAnswerCaps sync.Map // answer size limit -> payload bytes that fit

// dnsAnswerCapacity is how many payload bytes fit in an answer of at most
// limit bytes, to a query with the longest possible name (from dnstt).
func dnsAnswerCapacity(limit int) int {
	if v, ok := dnsAnswerCaps.Load(limit); ok {
		return v.(int)
	}
	label := bytes.Repeat([]byte("A"), 63)
	name, _ := dns.NewName([][]byte{label, label, label, label[:61]})
	resp := &dns.Message{
		Flags:      0x8400,
		Question:   []dns.Question{{Name: name, Type: dns.RRTypeTXT, Class: dns.ClassIN}},
		Answer:     []dns.RR{{Name: name, Type: dns.RRTypeTXT, Class: dns.ClassIN, TTL: dnsResponseTTL}},
		Additional: []dns.RR{{Name: dns.Name{}, Type: dns.RRTypeOPT, Class: 4096, Data: []byte{}}},
	}
	low, high := 0, 32768
	for low+1 < high {
		mid := (low + high) / 2
		resp.Answer[0].Data = dns.EncodeRDataTXT(make([]byte, mid))
		if buf, err := resp.WireFormat(); err == nil && len(buf) <= limit {
			low = mid
		} else {
			high = mid
		}
	}
	dnsAnswerCaps.Store(limit, low)
	return low
}

// dnsRoom is the same for a query whose name takes only so many bytes: an answer
// repeats it, so a shorter one leaves more room.
func dnsRoom(limit, name int) int {
	more := 255 - name
	return dnsAnswerCapacity(limit) + more - more/255 - 1
}

func dnsNameLen(name dns.Name) int {
	n := 1
	for _, label := range name {
		n += 1 + len(label)
	}
	return n
}

// dnsShortName is the longest name of a query whose answer takes as many of the
// server's packets as any: that of a poll, or of one with two acknowledgements.
func dnsShortName(domain dns.Name) int { return 100 + dnsNameLen(domain) }

// dnsPacket is the size of the server's packets. To a client that takes them in parts
// (see dnsPart) it is what fills an answer to a short query. To an older one it is a
// third of that, and no more than a small answer takes: a resolver that carried
// large answers a moment ago may ask for small ones now (see dnsMaxAnswerDelay), and
// a packet that is too large for those would hold up everything after it.
func dnsPacket(domain dns.Name, parts bool) int {
	const length = 2 // goes in front of each
	room := func(limit int) int { return dnsRoom(limit, dnsShortName(domain)) }
	if parts {
		return room(dnsBigAnswer) - length
	}
	return min(room(dnsSmallAnswer), room(dnsBigAnswer)/3) - length
}

// dnsPart is a packet that goes out in parts, over as many answers as it takes, so
// that each answer is full, however much room the resolver leaves. A part has the top
// bit of its length set, which goes in front of it, and then four bytes more: 28 bits
// that tell the packets apart, 3 for which part it is, and 1 for the last. Nothing
// later would notice parts of two packets put together, so a number must not come
// again while a part of an older packet may still be under way.
type dnsPart struct {
	tag, index uint32
	left       []byte
}

const (
	dnsPartBit   = 0x8000
	dnsPartHead  = 2 + 4
	dnsPartLeast = 64 // what is worth a part of its own
	dnsPartsMost = 8
	dnsPartsKept = 256
)

// put adds as much of the packet to the answer as its room allows, and returns the
// room that remains.
func (p *dnsPart) put(answer *bytes.Buffer, room int) int {
	n := min(len(p.left), room-dnsPartHead)
	if n <= 0 {
		return room
	}
	last := uint32(0)
	if n == len(p.left) {
		last = 1
	}
	_ = binary.Write(answer, binary.BigEndian, uint16(dnsPartBit|n))
	_ = binary.Write(answer, binary.BigEndian, p.tag<<4|p.index<<1|last)
	answer.Write(p.left[:n])
	p.left, p.index = p.left[n:], p.index+1
	if p.index == dnsPartsMost {
		p.left = nil // answers got so small that it takes too many: KCP sends it again
	}
	return room - dnsPartHead - n
}

// dnsParts puts packets together again.
type dnsParts map[uint32]*dnsWhole

type dnsWhole struct {
	at    time.Time
	parts [dnsPartsMost][]byte
	have  int
	want  int // 0 until the last one came
}

// add takes a part and returns the packet if it is complete.
func (d dnsParts) add(head uint32, data []byte, now time.Time) []byte {
	tag, index := head>>4, head>>1&(dnsPartsMost-1)
	w := d[tag]
	if w == nil {
		if len(d) >= dnsPartsKept { // those that miss a part for good
			maps.DeleteFunc(d, func(_ uint32, w *dnsWhole) bool { return now.Sub(w.at) > dnsAskedLost })
		}
		w = &dnsWhole{at: now}
		d[tag] = w
	}
	if w.parts[index] == nil {
		w.parts[index] = data
		w.have++
	}
	if head&1 == 1 {
		w.want = int(index) + 1
	}
	if w.have != w.want {
		return nil
	}
	delete(d, tag)
	return bytes.Join(w.parts[:w.want], nil)
}

// A client says how large the answers it can receive are with the first byte
// of its id, which the server sees in every query.
func dnsSmallClient(id turbotunnel.ClientID) bool { return id[0]&1 == 1 }

func dnsClassLimit(small bool) int {
	if small {
		return dnsSmallAnswer
	}
	return dnsBigAnswer
}

// ---- server ---------------------------------------------------------------

type dnsRecord struct {
	at    time.Time
	resp  *dns.Message
	addr  net.Addr
	conn  net.PacketConn
	id    turbotunnel.ClientID
	limit int // payload bytes this answer may carry
}

type dnsServer struct {
	door     directDoor
	peers    dnsPeers
	probes   dnsRation
	live     sync.Map // mux -> the token it logged in with ("" until it has)
	sessions sync.Map // the client ids that KCP has a session with -> whether they take parts
	again    sync.Map // the same ids -> *dnsSession
	adm      *admin
	ns       dns.Name // the name server's own name, see DNSConfig.NSName
	domain   dns.Name
	ip       netip.Addr
	tt       *turbotunnel.QueuePacketConn
	ch       chan *dnsRecord
}

// dnsFirst is the server's UDP socket as QUIC sees it: DNS queries are taken
// out and answered on the way, and only what is not DNS reaches QUIC, which is
// how a client that can reach the server directly talks to it.
type dnsFirst struct {
	u      *net.UDPConn
	handle func(p []byte, addr net.Addr, conn net.PacketConn) bool
}

func (c *dnsFirst) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.u.ReadFrom(p)
		if err != nil || !c.handle(p[:n], addr, c.u) {
			return n, addr, err
		}
	}
}
func (c *dnsFirst) WriteTo(p []byte, addr net.Addr) (int, error) { return c.u.WriteTo(p, addr) }
func (c *dnsFirst) Close() error                                 { return c.u.Close() }
func (c *dnsFirst) LocalAddr() net.Addr                          { return c.u.LocalAddr() }
func (c *dnsFirst) SetDeadline(t time.Time) error                { return c.u.SetDeadline(t) }
func (c *dnsFirst) SetReadDeadline(t time.Time) error            { return c.u.SetReadDeadline(t) }
func (c *dnsFirst) SetWriteDeadline(t time.Time) error           { return c.u.SetWriteDeadline(t) }

// DNSListenAddrs returns where the DNS tunnel listens by default: port 53 on
// each of the machine's own addresses. (Not on every address at once: a local
// resolver such as systemd-resolved holds port 53 on a loopback address, and
// that would collide.)
func DNSListenAddrs() []string {
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			out = append(out, net.JoinHostPort(n.IP.String(), "53"))
		}
	}
	return out
}

// DirectListenAddr is where the server takes direct connections by default, over
// both UDP and TCP.
const DirectListenAddr = ":" + directPort

// directDoor counts the direct connections that have not logged in, each of
// which costs memory: only so many are kept at a time, and only a part of them
// for any one neighbourhood of addresses, so that one attacker cannot hold every
// place and keep the members out.
type directDoor struct {
	mu    sync.Mutex
	total int
	by    map[netip.Prefix]int
}

const (
	directStrangers, directPerNet = 128, 16
	directLoginTime               = 10 * time.Second // to get past the door; clients give up after directTimeout
)

// enter takes a place for a connection from addr, until leave is called.
func (d *directDoor) enter(addr net.Addr) (leave func(), ok bool) {
	network := netOf(addr)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.total >= directStrangers || d.by[network] >= directPerNet {
		return nil, false
	}
	if d.by == nil {
		d.by = map[netip.Prefix]int{}
	}
	d.total++
	d.by[network]++
	return sync.OnceFunc(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.total--
		if d.by[network]--; d.by[network] == 0 {
			delete(d.by, network)
		}
	}), true
}

// netOf is the neighbourhood an address is counted under.
func netOf(addr net.Addr) netip.Prefix {
	ap, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return netip.Prefix{}
	}
	network, _ := ap.Addr().Unmap().Prefix(24)
	return network
}

type doorKey struct{} // context key: a QUIC connection's leave function

// portRetry is how often addresses that could not be used are tried again.
var portRetry = time.Minute

// ServeDNS serves clients with an access code until ctx ends or a port is lost:
// the DNS tunnel and direct connections on the UDP addresses listen returns, and
// direct connections alone, over UDP and TCP, on those in direct. An address that
// cannot be used does not keep the others from being served, and is tried again
// later; ready is told which are served, and what was wrong with the rest, now and
// whenever one more is.
func (sv *Server) ServeDNS(ctx context.Context, listen func() []string, direct []string, ready func(serving []string, failed error)) error {
	sv.adm.mu.Lock()
	cfg := sv.adm.cfg.DNS
	sv.adm.mu.Unlock()
	if cfg == nil || cfg.Host() == "" {
		return errors.New("access codes are not set up")
	}
	var domain, ns dns.Name
	if cfg.Domain != "" {
		var err error
		if domain, err = dns.ParseName(cfg.Domain); err != nil {
			return err
		}
		ns, _ = dns.ParseName(cfg.NSName())
	}
	d := &dnsServer{
		adm: sv.adm, domain: domain, ns: ns,
		tt: turbotunnel.NewQueuePacketConn(turbotunnel.DummyAddr{}, 2*dnsSessionIdle),
		ch: make(chan *dnsRecord, 256),
	}
	d.ip, _ = netip.ParseAddr(cfg.IP)
	tlsConf := cfg.serverTLS()
	// The same after a restart: with it the server tells clients at once that it does
	// not have their connection any more.
	reset := quic.StatelessResetKey(sha256.Sum256(append([]byte("stateless reset"), cfg.Key...)))

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ln, err := kcp.ServeConn(nil, 0, 0, d.tt)
	if err != nil {
		return err
	}
	var sockets []func() // closes those that QUIC runs on
	defer func() {
		ln.Close()
		d.tt.Close()
		// The clients before their sockets: a closed socket cannot tell them, and one
		// that sends nothing would then notice only after 30 seconds. All at once,
		// as one that does not listen can take seconds.
		var told sync.WaitGroup
		d.live.Range(func(m, _ any) bool { told.Go(func() { m.(mux).Close() }); return true })
		told.Wait()
		for _, shut := range sockets {
			shut()
		}
	}()
	go d.acceptKCP(ln, tlsConf)
	go d.sendLoop(ctx, d.ch, 0)

	lost := make(chan error)
	lose := func(err error) {
		select {
		case lost <- err:
		case <-ctx.Done():
		}
	}
	// serveQUIC takes direct connections on a socket, which it closes in the end.
	serveQUIC := func(u net.PacketConn, addr, how string) error {
		// A newcomer proves its address (one more round trip) before a
		// handshake is begun for it: the address on a first packet is only
		// claimed, and handshakes cost memory and send data back.
		tr := &quic.Transport{Conn: u, VerifySourceAddress: func(net.Addr) bool { return true }, StatelessResetKey: &reset}
		// The place at the door is taken before the handshake, not after it.
		tr.ConnContext = func(ctx context.Context, c *quic.ClientInfo) (context.Context, error) {
			leave, ok := d.door.enter(c.RemoteAddr)
			if !ok {
				return nil, errors.New("too many connections without a login")
			}
			context.AfterFunc(ctx, leave) // when the connection ends, however it does
			return context.WithValue(ctx, doorKey{}, leave), nil
		}
		ql, err := tr.Listen(tlsConf, dnsServerQUICConf)
		if err != nil {
			u.Close()
			return err
		}
		sockets = append(sockets, func() { tr.Close(); u.Close() })
		go func() {
			for {
				conn, err := ql.Accept(ctx)
				if err != nil {
					lose(fmt.Errorf("lost %s: %w", addr, err))
					return
				}
				setCongestion(conn)
				go d.serve(quicMux{conn: conn}, how, hostOf(conn.RemoteAddr()), directLoginTime, nil, conn.Context().Value(doorKey{}).(func()), nil)
			}
		}()
		return nil
	}
	var serving, tcpDNS []string
	// open begins to serve the addresses that are not served yet.
	open := func() (more bool, failed error) {
		try := func(name string, serve func() error) {
			if slices.Contains(serving, name) {
				return
			}
			if err := serve(); err != nil {
				failed = errors.Join(failed, err)
				return
			}
			serving, more = append(serving, name), true
		}
		for _, addr := range listen() {
			try("UDP "+addr, func() error {
				u, err := listenUDP(addr)
				if err != nil {
					return err
				}
				// QUIC reads the socket; DNS queries are served from inside its reads.
				return serveQUIC(&dnsFirst{u: u, handle: d.handle}, "UDP "+addr, "DNS, straight on port 53")
			})
			if !slices.Contains(tcpDNS, addr) { // resolvers may ask by it; nothing depends on it
				if l, err := net.Listen("tcp4", addr); err == nil {
					tcpDNS = append(tcpDNS, addr)
					context.AfterFunc(ctx, func() { l.Close() })
					go d.serveTCP(l)
				}
			}
		}
		for _, addr := range direct {
			try("UDP "+addr, func() error {
				u, err := listenUDP(addr)
				if err != nil {
					return err
				}
				// The bare socket, which QUIC drives faster than one behind dnsFirst.
				return serveQUIC(u, "UDP "+addr, "HTTPS")
			})
			try("TCP "+addr, func() error {
				lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error { return c.Control(tuneTCP) }}
				l, err := lc.Listen(ctx, "tcp4", addr)
				if err != nil {
					return fmt.Errorf("cannot listen on TCP %s: %w", addr, err)
				}
				context.AfterFunc(ctx, func() { l.Close() })
				go func() { lose(fmt.Errorf("lost TCP %s: %w", addr, d.acceptTCP(l, cfg))) }()
				return nil
			})
		}
		return more, failed
	}
	again := time.NewTicker(portRetry)
	defer again.Stop()
	switch more, failed := open(); {
	case !more && failed == nil:
		return errors.New("this machine has no network address yet")
	case !more:
		return failed
	case ready != nil:
		ready(slices.Clone(serving), failed)
	}
	// The owner removes a user, or replaces a code, from the command line, and
	// the server learns of it by the file changing: end those sessions.
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			d.live.Range(func(m, token any) bool {
				if token != "" {
					if _, once, ok := d.adm.dnsUser(token.(string)); !ok || once {
						go m.(mux).Close()
					}
				}
				return true
			})
		case <-again.C:
			if more, failed := open(); more && ready != nil {
				ready(slices.Clone(serving), failed)
			}
		case err := <-lost:
			if ctx.Err() == nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func listenUDP(addr string) (*net.UDPConn, error) {
	ua, err := net.ResolveUDPAddr("udp4", strings.TrimSpace(addr))
	if err != nil {
		return nil, err
	}
	u, err := net.ListenUDP("udp4", ua)
	if err != nil {
		return nil, fmt.Errorf("cannot listen on UDP %s: %w", addr, err)
	}
	return u, nil
}

// acceptTCP takes direct connections over TCP until the listener fails.
func (d *dnsServer) acceptTCP(l net.Listener, cfg *DNSConfig) error {
	conf, err := cfg.webTLS()
	if err != nil {
		return err
	}
	for {
		conn, err := l.Accept()
		if acceptAgain(err) {
			continue
		}
		if err != nil {
			return err
		}
		leave, ok := d.door.enter(conn.RemoteAddr())
		if !ok {
			conn.Close()
			continue
		}
		go func() {
			defer leave()
			defer conn.Close()
			if m, session, err := webAccept(conn, conf); err == nil && m != nil {
				d.serve(m, "HTTPS, over TCP", hostOf(conn.RemoteAddr()), directLoginTime, nil, leave, func(shown string) (name, token string, proof []byte, once, ok bool) {
					name, token, once, ok = d.adm.dnsUserBy(shown, func(token string) string { return webToken(token, session) })
					return name, token, cfg.webProof(session), once, ok
				})
			}
		}()
	}
}

// handle answers p if it is a DNS query, and reports whether it was one.
func (d *dnsServer) handle(p []byte, addr net.Addr, conn net.PacketConn) bool {
	// The port is open to the whole internet and this runs on the one goroutine
	// that reads it, so a packet is sized up before anything is spent on it.
	switch dnsQueryShape(p, len(d.domain)+dnsMaxDataLabels) {
	case notDNS:
		return false // QUIC's
	case badDNS:
		return true
	}
	if len(d.domain) == 0 {
		return true // no DNS tunnel here
	}
	query, err := dns.MessageFromWireFormat(p)
	if err != nil || query.Flags&0x8000 != 0 || len(query.Question) != 1 {
		return true
	}
	question := query.Question[0]
	prefix, ok := question.Name.TrimSuffix(d.domain)
	if !ok || query.Opcode() != 0 {
		return true // somebody else's zone: this is no resolver, say nothing
	}
	resp := &dns.Message{
		ID:       query.ID,
		Flags:    0x8400 | query.Flags&0x0100, // an authoritative response; "recursion desired" as asked
		Question: query.Question,
	}
	size := dnsSmallAnswer
	_, byTCP := conn.(tcpAnswer)
	if byTCP {
		size = dnsTCPAnswer
	}
	for _, rr := range query.Additional {
		if rr.Type == dns.RRTypeOPT && len(resp.Additional) == 0 {
			resp.Additional = []dns.RR{{Name: dns.Name{}, Type: dns.RRTypeOPT, Class: 4096, Data: []byte{}}}
			size = max(int(rr.Class), size)
		}
	}
	answer := func(rrtype uint16, data []byte) {
		resp.Answer = []dns.RR{{Name: question.Name, Type: rrtype, Class: dns.ClassIN, TTL: dnsResponseTTL, Data: data}}
	}
	reply := func() bool {
		if buf, err := resp.WireFormat(); err == nil {
			_, _ = conn.WriteTo(buf, addr)
		}
		return true
	}
	// Anything under the domain that is not tunnel traffic is answered "no such
	// record", never "no such name": resolvers that ask label by label would
	// take the latter to cover every name below it.
	switch {
	case len(prefix) == 0:
		// The domain itself: its address is how clients find the server to
		// talk to it directly.
		switch {
		case question.Type == 1 && d.ip.Is4():
			ip := d.ip.As4()
			answer(1, ip[:])
		case question.Type == 2: // NS: resolvers check that a delegation is answered for
			answer(2, dnsWireName(d.ns))
		case question.Type == 6: // SOA
			rname, _ := dns.NewName(append([][]byte{[]byte("hostmaster")}, d.domain...))
			soa := append(dnsWireName(d.ns), dnsWireName(rname)...)
			answer(6, binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(soa, 1), 3600), 600), 604800), 60))
		}
		return reply()
	case question.Type != dns.RRTypeTXT:
		return reply()
	}
	if len(prefix[0]) > 3 && string(bytes.ToLower(prefix[0][:3])) == "pm-" {
		if data := d.tuneProbe(prefix, size); data != nil {
			answer(dns.RRTypeTXT, dns.EncodeRDataTXT(data))
			return reply()
		}
		return true
	}
	if len(prefix[0]) > 3 && (prefix[0][0]|0x20) == 'p' && prefix[0][2] == '-' {
		// A probe: fill an answer as full as this path may carry, so the
		// client learns what gets through. A full answer is twenty times the
		// size of its question, and the question's sender is only claimed:
		// they are rationed, so that nobody can be flooded through us.
		if !d.probes.allow(addr) {
			return true // no answer at all: the client asks again a moment later
		}
		small := prefix[0][1]|0x20 == 's'
		n := dnsRoom(min(size, dnsClassLimit(small)), dnsNameLen(question.Name))
		answer(dns.RRTypeTXT, dns.EncodeRDataTXT(bytes.Repeat([]byte{dnsProbeFill}, n)))
		return reply()
	}
	encoded := bytes.ToUpper(bytes.Join(prefix, nil))
	payload := make([]byte, dnsBase32.DecodedLen(len(encoded)))
	n, err := dnsBase32.Decode(payload, encoded)
	var id turbotunnel.ClientID
	if err != nil || n < len(id) {
		return reply()
	}
	copy(id[:], payload)
	var packets [][]byte
	for r := bytes.NewReader(payload[len(id):n]); ; {
		p, err := dnsNextPacket(r)
		if err != nil {
			break
		}
		packets = append(packets, p)
	}
	if _, here := d.sessions.Load(id); !here && slices.ContainsFunc(packets, dnsMidSession) {
		answer(dns.RRTypeTXT, dns.EncodeRDataTXT(dnsForgotten))
		return reply()
	}
	if !d.peers.admit(id, func() bool { member, _ := d.adm.dnsMember(id); return member }) {
		return reply() // full: no state for one more stranger
	}
	most, ch := dnsClassLimit(dnsSmallClient(id)), d.ch
	var same *dnsSame
	if s, ok := d.again.Load(id); ok {
		s := s.(*dnsSession)
		tune := s.again.tuning()
		if tune.Cut && !byTCP {
			resp.Flags |= 0x0200 // the resolver asks again over TCP
			s.cut.Add(1)
			return reply()
		}
		if most = max(most, tune.Answer); byTCP {
			most = max(most, tune.TCPAnswer)
			s.tcp.Add(1)
		}
		s.asked.Add(1)
		if own := s.own.Load(); own != nil {
			ch = *own
		}
		for _, p := range packets {
			s.again.in(p, time.Now())
			s.in.Add(1)
		}
		if tune.Same {
			same = &s.same
		}
	}
	for _, p := range packets {
		d.tt.QueueIncoming(p, id)
	}
	rec := &dnsRecord{at: time.Now(), resp: resp, addr: addr, conn: conn, id: id, limit: dnsRoom(min(size, most), dnsNameLen(question.Name))}
	if same != nil {
		if data := same.get(question.Name, rec.at); data != nil && len(data) <= rec.limit {
			answer(dns.RRTypeTXT, dns.EncodeRDataTXT(data))
			return reply()
		}
	}
	select {
	case ch <- rec:
	default: // overloaded: the client asks again
	}
	return true
}

const dnsProbeFill = 0x55

// dnsForgotten answers a client that goes on with a session this server does not
// have: it was restarted, or the client was silent for too long. Otherwise the
// client would learn it only from more than a minute of silence. It reads as a
// packet's length with no packet, which clients that do not know it skip.
var dnsForgotten = []byte{0xff, 0xff}

// dnsMidSession reports whether a KCP packet belongs to a session under way: its
// sender has received something in it already.
func dnsMidSession(p []byte) bool {
	const una, header = 16, 24 // where the number of the next packet it waits for is
	return len(p) >= header && binary.LittleEndian.Uint32(p[una:]) > 0
}

// dnsMaxDataLabels is how many labels a tunnel query's data can take: 250
// characters at most, in labels of up to 63.
const dnsMaxDataLabels = 5

const (
	isDNS  = iota // a DNS query worth parsing
	notDNS        // not a DNS query at all
	badDNS        // a DNS query that is none of ours: to drop
)

// dnsQueryShape sizes up a packet from the internet without allocating: is it
// a plain DNS query with one question, a name of at most maxLabels labels, and
// nothing after it but an EDNS record or two?
func dnsQueryShape(p []byte, maxLabels int) int {
	if len(p) < 12 || p[2]&0x80 != 0 || p[4] != 0 || p[5] != 1 || p[6]|p[7]|p[8]|p[9]|p[10] != 0 {
		return notDNS
	}
	if p[11] > 2 || len(p) > 700 {
		return badDNS
	}
	at, labels := 12, 0
	for {
		if at >= len(p) || p[at] > 63 { // off the end, or a pointer: no query's name has one
			return badDNS
		}
		if p[at] == 0 {
			break
		}
		at += 1 + int(p[at])
		if labels++; labels > maxLabels || at > 12+254 {
			return badDNS
		}
	}
	if at+5 > len(p) {
		return badDNS
	}
	return isDNS
}

// dnsRation lets a limited number of probe answers out per second, in all and
// to any one neighbourhood of addresses.
type dnsRation struct {
	mu     sync.Mutex
	second int64
	total  int
	by     map[netip.Prefix]int
}

// The second is what protects others from being flooded, the first this server's line.
const dnsProbesPerSecond, dnsProbesPerNet = 2000, 10

func (r *dnsRation) allow(addr net.Addr) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := time.Now().Unix(); now != r.second {
		r.second, r.total, r.by = now, 0, map[netip.Prefix]int{}
	}
	network := netOf(addr)
	if r.total >= dnsProbesPerSecond || r.by[network] >= dnsProbesPerNet {
		return false
	}
	r.total++
	r.by[network]++
	return true
}

// dnsPeers bounds what strangers can make the server remember. Every client id
// seen costs memory, a query names any id it likes, and its sender is only
// claimed; so only so many ids that have not logged in are entertained at a
// time, each for as long as a login may take. An id that shows its client holds
// an access code (see dnsClientID) is counted apart, so that a flood of made-up
// ones cannot keep members out.
type dnsPeers struct {
	mu   sync.Mutex
	seen map[turbotunnel.ClientID]dnsPeer
}

type dnsPeer struct {
	since  time.Time // zero = logged in: stays until its session ends
	member bool      // its id was made with an access code
}

const (
	dnsStrangers    = 256
	dnsStrangerTime = 40 * time.Second // a login takes dnsHandshakeBudget at most
)

// dnsClientID makes the id a client is known by for one session: the first half
// is random but for the bit that dnsSmallClient reads, the second is a mark of
// the first that only a holder of the access token (hex) can make.
func dnsClientID(token string, small bool) turbotunnel.ClientID {
	id := turbotunnel.NewClientID()
	id[0] &^= 1
	if small {
		id[0] |= 1
	}
	copy(id[4:], dnsMark(token, id, true))
	return id
}

// dnsMark is another one for a client that takes packets in parts, see dnsPart.
func dnsMark(token string, id turbotunnel.ClientID, parts bool) []byte {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write(id[:4])
	if parts {
		mac.Write([]byte("parts"))
	}
	return mac.Sum(nil)[:4]
}

// admit reports whether the server will keep state for the client id; member
// tells whether the id is marked with an access code. The mark is no login: it
// only decides whose places the id takes.
func (d *dnsPeers) admit(id turbotunnel.ClientID, member func() bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, known := d.seen[id]; known {
		return true
	}
	now := dnsPeer{time.Now(), member()}
	waiting := 0 // of the same kind
	for other, p := range d.seen {
		switch {
		case p.since.IsZero():
		case now.since.Sub(p.since) > dnsStrangerTime:
			delete(d.seen, other)
		case p.member == now.member:
			waiting++
		}
	}
	if waiting >= dnsStrangers {
		return false
	}
	if d.seen == nil {
		d.seen = map[turbotunnel.ClientID]dnsPeer{}
	}
	d.seen[id] = now
	return true
}

func (d *dnsPeers) keep(id turbotunnel.ClientID) {
	d.mu.Lock()
	d.seen[id] = dnsPeer{}
	d.mu.Unlock()
}

// in reports whether the client is logged in.
func (d *dnsPeers) in(id turbotunnel.ClientID) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, known := d.seen[id]
	return known && p.since.IsZero()
}

func (d *dnsPeers) forget(id turbotunnel.ClientID) {
	d.mu.Lock()
	delete(d.seen, id)
	d.mu.Unlock()
}

// dnsWireName encodes a name as it appears inside a record.
func dnsWireName(name dns.Name) []byte {
	var out []byte
	for _, label := range name {
		out = append(append(out, byte(len(label))), label...)
	}
	return append(out, 0)
}

// dnsNextPacket reads a length-prefixed packet from a query's payload. A length
// of 224 or more is padding to skip.
func dnsNextPacket(r *bytes.Reader) ([]byte, error) {
	for {
		prefix, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		if prefix >= 224 {
			if _, err := io.CopyN(io.Discard, r, int64(prefix-224)); err != nil {
				return nil, err
			}
			continue
		}
		p := make([]byte, prefix)
		_, err = io.ReadFull(r, p)
		return p, err
	}
}

// sendLoop answers the queries that carried tunnel data, each with as much of
// its client's pending data as fits, waiting a moment for some to arrive
// (from dnstt). The packets that go out in parts are numbered from tag on.
func (d *dnsServer) sendLoop(ctx context.Context, ch <-chan *dnsRecord, tag uint32) {
	var waiting []*dnsRecord
	started := map[turbotunnel.ClientID]*dnsPart{} // packets of which a part has gone out
	tick := time.NewTicker(dnsLook)
	defer tick.Stop()
	for {
		var rec *dnsRecord
		if len(waiting) > 0 {
			rec, waiting = waiting[0], waiting[1:]
		} else {
			select {
			case rec = <-ch:
			case <-ctx.Done():
				return
			}
		}
		var payload bytes.Buffer
		limit := rec.limit
		parts, _ := d.sessions.Load(rec.id)
		s := &dnsSession{}
		if a, ok := d.again.Load(rec.id); ok {
			s = a.(*dnsSession)
		}
		again := &s.again
		tune := again.tuning()
		hold := millis(tune.Hold)
		var look <-chan time.Time
		if tune.Keep > 0 { // it may have waited behind others
			hold, look = max(0, hold-time.Since(rec.at)), tick.C
		}
		timer := time.NewTimer(hold)
		if part := started[rec.id]; part != nil {
			limit = part.put(&payload, limit)
			if len(part.left) == 0 {
				delete(started, rec.id)
			}
			timer.Reset(0) // the rest of the answer takes only what is ready at once
		}
		var spare []byte // what KCP repeats, for an answer that would be empty
		for started[rec.id] == nil {
			var p []byte
			unstash, outgoing := d.tt.Unstash(rec.id), d.tt.OutgoingQueue(rec.id)
			expired := false
			if p = again.lost(time.Now()); p == nil && tune.First {
				p = again.next(time.Now())
			}
			fresh := p == nil
			select {
			case p = <-only(unstash, fresh):
			default:
				if !fresh {
					break
				}
				select {
				case p = <-unstash:
				case p = <-outgoing:
				default:
					for now := false; !now; {
						now = true
						select {
						case p = <-unstash:
						case p = <-outgoing:
						case <-timer.C:
							expired = true
						case r := <-ch: // too many queries wait: answer this one now
							waiting = append(waiting, r)
							now = len(waiting) > tune.Keep
						case <-look:
							p = again.next(time.Now())
							fresh = p == nil
							now = !fresh
						case <-ctx.Done():
							timer.Stop()
							return
						}
					}
				}
			}
			// After the first packet, or with another query waiting, take only
			// what is ready at once.
			if !expired && !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(0)
			if fresh {
				if confirmed, sent := again.known(p); confirmed {
					continue
				} else if sent {
					spare = p
					continue
				}
			}
			if len(p) == 0 && payload.Len() == 0 {
				if p, fresh = again.next(time.Now()), false; p == nil {
					p, fresh = spare, true
				}
			}
			if !fresh && len(p) > 0 {
				s.again2.Add(1)
			}
			if len(p) == 0 {
				break
			}
			if parts == true && 2+len(p) > limit && (limit >= dnsPartHead+dnsPartLeast || payload.Len() == 0) {
				if fresh {
					again.out(p, time.Now())
				}
				tag++
				part := &dnsPart{tag: tag, left: p}
				if part.put(&payload, limit); len(part.left) > 0 {
					started[rec.id] = part
				}
				for id := range started { // of clients that are gone
					if _, here := d.sessions.Load(id); !here {
						delete(started, id)
					}
				}
				break
			}
			limit -= 2 + len(p)
			if limit < 0 {
				// Does not fit: first in the next answer. Not even a first
				// packet is sent larger than the query allows (resolvers of
				// one network can differ in what they accept): it waits for
				// a query that does, and if none comes the session times out
				// and the client finds its level again.
				if fresh {
					d.tt.Stash(p, rec.id)
				}
				break
			}
			if fresh {
				again.out(p, time.Now())
			}
			_ = binary.Write(&payload, binary.BigEndian, uint16(len(p)))
			payload.Write(p)
		}
		timer.Stop()
		q := rec.resp.Question[0]
		rec.resp.Answer = []dns.RR{{Name: q.Name, Type: q.Type, Class: q.Class, TTL: dnsResponseTTL, Data: dns.EncodeRDataTXT(payload.Bytes())}}
		s.answers.Add(1)
		if payload.Len() == 0 {
			s.empty.Add(1)
		} else if tune.Same {
			s.same.put(q.Name, payload.Bytes(), time.Now())
		}
		if buf, err := rec.resp.WireFormat(); err == nil {
			_, _ = rec.conn.WriteTo(buf, rec.addr)
		}
	}
}

const dnsStrangerWindow = 32 // packets

func (d *dnsServer) acceptKCP(ln *kcp.Listener, tlsConf *tls.Config) {
	for {
		conn, err := ln.AcceptKCP()
		if err != nil {
			return
		}
		id, _ := conn.RemoteAddr().(turbotunnel.ClientID)
		small := dnsSmallClient(id)
		_, parts := d.adm.dnsMember(id)
		dnsTuneKCP(conn, dnsPacket(d.domain, parts))
		// Whatever arrives ahead of its turn is kept, 1500 bytes for each piece. A stranger
		// gets no more of that than a login needs.
		conn.SetWindowSize(turbotunnel.QueueSize/2, dnsStrangerWindow)
		how := "DNS, slow way"
		if small {
			how = "DNS, slowest way"
		}
		ctx, end := context.WithCancel(context.Background())
		session := &dnsSession{conn: conn, id: id}
		session.start = func(ch chan *dnsRecord) { go d.sendLoop(ctx, ch, dnsOwnTag) }
		d.again.Store(id, session)
		d.sessions.Store(id, parts) // before the client receives anything, see dnsMidSession
		go func() {
			defer end()
			defer d.again.Delete(id)
			defer d.sessions.Delete(id)
			// Only an id that logged in is forgotten when its session ends. One
			// that did not keeps its place until it ages out: freeing it at
			// once would let a stream of made-up ids through the cap.
			kept := false
			defer func() {
				if kept {
					d.peers.forget(id)
				}
			}()
			m, err := dnsStack(conn, func(c net.Conn) *tls.Conn { return tls.Server(c, tlsConf) }, false)
			if err != nil {
				conn.Close()
				return
			}
			d.serve(m, how, "", dnsHandshakeBudget, session.set, func() {
				kept = true
				d.peers.keep(id)
				conn.SetWindowSize(turbotunnel.QueueSize/2, turbotunnel.QueueSize/2)
			}, nil)
			conn.Close()
		}()
	}
}

// serve admits a client by its token, which must come within the time given, and
// serves its flows. admitted is called once it has logged in.
func (d *dnsServer) serve(m mux, how, from string, within time.Duration, tune func(string) string, admitted func(), web func(shown string) (name, token string, proof []byte, once, ok bool)) {
	d.live.Store(m, "")
	defer d.live.Delete(m)
	defer m.Close()
	giveUp := time.AfterFunc(within, func() { m.Close() })
	defer giveUp.Stop()
	st, err := m.Accept()
	if err != nil {
		return
	}
	kind, token, err := readHeader(st)
	var name string
	var proof []byte
	var once, ok bool
	switch {
	case err != nil:
	case kind == kindAuth:
		name, once, ok = d.adm.dnsUser(token)
	case kind == kindWebAuth && web != nil:
		name, token, proof, once, ok = web(token)
	}
	// The verdict must be read before the stream goes: end our side only,
	// and let the client close.
	say := func(verdict byte, proof ...byte) {
		_, _ = st.Write(append([]byte{verdict}, proof...))
		closeWrite(st)
		_, _ = io.Copy(io.Discard, st)
		st.Close()
	}
	if !ok {
		say(0)
		return
	}
	// All of this before the client hears of it: it may use the session at once.
	giveUp.Stop()
	if once { // still a stranger, but for being let join
		_ = st.SetDeadline(time.Now().Add(15 * time.Second))
		say(1, proof...)
		d.adm.serveJoin(m, token)
		return
	}
	d.live.Store(m, token)
	if y, ok := m.(yamuxMux); ok && y.mem != nil {
		y.mem.member.Store(true)
	}
	admitted()
	_ = st.SetDeadline(time.Now().Add(15 * time.Second))
	say(1, proof...)
	serveMux(m, d.adm, visitor{who: name, how: how, from: from, key: token, tune: tune}, func() rank { return d.adm.codeRank(name) })
}

// hostOf is a client's address without the port.
func hostOf(addr net.Addr) string {
	ap, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return ""
	}
	return ap.Addr().Unmap().String()
}

// ---- both ends --------------------------------------------------------------

func dnsTuneKCP(conn *kcp.UDPSession, mtu int) {
	conn.SetStreamMode(true)
	conn.SetWriteDelay(true) // a moment for small writes to fill a packet
	// Resolvers lose answers without the line being full, so a packet is sent
	// again as soon as two later ones arrived, and KCP's own congestion window is
	// off, as dnstt has it.
	conn.SetNoDelay(0, 10, 2, 1)
	// The client says how much of the server's window to use, see dnsDialKCP.
	conn.SetWindowSize(turbotunnel.QueueSize/2, turbotunnel.QueueSize/2)
	conn.SetMtu(mtu)
}

// dnsYamuxConf is for a session over conn. A silent path is given up after its
// write timeout: a DNS tunnel can stall for long and recover, TCP should not.
func dnsYamuxConf(conn net.Conn) *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.KeepAliveInterval = 15 * time.Second
	cfg.ConnectionWriteTimeout = time.Minute
	// yamux queues 64 messages, whatever their size, and who comes next waits
	// behind them. On a slow line large ones would be many seconds.
	cfg.MaxMessageSize = 1 << 10
	if _, tcp := conn.(*net.TCPConn); tcp {
		cfg.MaxMessageSize = 4 << 10
		cfg.ConnectionWriteTimeout = 20 * time.Second
	}
	cfg.LogOutput = io.Discard
	return cfg
}

// muxMemory bounds what the client of a yamux session can make the server hold.
// Each stream may be sent 256 KB before anybody reads it, and up to 16 MB once
// its window has grown. A stranger gets the stream to log in on and one to
// spare. A member's streams are all taken (yamux has its own limit, 1000), but
// their windows stop growing when the session's share is used up.
type muxMemory struct {
	member  atomic.Bool
	streams atomic.Int32 // opened by a stranger
	grown   atomic.Int64 // bytes the windows have grown by
}

const muxGrowth = 32 << 20 // as much as quicConf gives a connection

var errStranger = errors.New("too many streams before the login")

// stream is called by yamux for every new stream.
func (m *muxMemory) stream() (yamux.MemoryManager, error) {
	if !m.member.Load() && m.streams.Add(1) > 2 {
		return nil, errStranger // this ends the session
	}
	return &muxStream{m: m}, nil
}

// muxStream is one stream's part of it.
type muxStream struct {
	m      *muxMemory
	opened bool
	grown  int64
}

func (s *muxStream) ReserveMemory(size int, _ uint8) error {
	if !s.opened { // the window every stream starts with
		s.opened = true
		return nil
	}
	if s.m.grown.Add(int64(size)) > muxGrowth {
		s.m.grown.Add(-int64(size))
		return errors.New("the session has its share of memory") // the window stays as it is
	}
	s.grown += int64(size)
	return nil
}

func (s *muxStream) ReleaseMemory(int) {} // yamux only uses Done
func (s *muxStream) Done()             { s.m.grown.Add(-s.grown); s.grown = 0 }

// dnsStack puts TLS and stream multiplexing on a KCP session or TCP connection.
func dnsStack(conn net.Conn, wrap func(net.Conn) *tls.Conn, client bool) (mux, error) {
	tc := wrap(conn)
	budget := dnsHandshakeBudget
	if _, tcp := conn.(*net.TCPConn); tcp {
		budget = directLoginTime
	}
	_ = conn.SetDeadline(time.Now().Add(budget))
	if err := tc.Handshake(); err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	var under net.Conn = tc
	var gate *yamuxGate
	if _, slow := conn.(*kcp.UDPSession); slow {
		gate = newYamuxGate(tc)
		under = gate
	}
	if client {
		y, err := yamux.Client(under, dnsYamuxConf(conn), nil)
		if err != nil {
			return nil, err
		}
		return yamuxMux{y: y, gate: gate}, nil
	}
	mem := &muxMemory{}
	y, err := yamux.Server(under, dnsYamuxConf(conn), mem.stream)
	if err != nil {
		return nil, err
	}
	return yamuxMux{y: y, mem: mem, gate: gate}, nil
}

// directQUICConf is for QUIC over the open internet rather than over a call:
// start with packets any path carries and let QUIC find out what more fits.
var directQUICConf = func() *quic.Config {
	c := quicConf.Clone()
	c.InitialPacketSize = 1200
	c.DisablePathMTUDiscovery = false
	return c
}()

// dnsServerQUICConf starts with small windows, which grow as they are used: a
// stranger may fill them, and nobody reads what a stranger sends.
var dnsServerQUICConf = func() *quic.Config {
	c := directQUICConf.Clone()
	c.InitialStreamReceiveWindow, c.InitialConnectionReceiveWindow = 128<<10, 256<<10
	c.MaxIncomingStreams = 1024                  // open streams cost memory too; as many as over TCP
	c.HandshakeIdleTimeout = directLoginTime / 2 // the whole handshake may take twice this
	return c
}()

// ErrDNSDenied means the server does not know the access code (any more).
var ErrDNSDenied = errors.New("the server does not accept this device or its access code (any more); ask an admin of the server for a new code")

// dnsLogin presents the client's token on a fresh session.
func dnsLogin(m mux, token []byte) error {
	st, err := m.Open()
	if err != nil {
		return err
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(dnsHandshakeBudget))
	if err := writeHeader(st, kindAuth, hex.EncodeToString(token)); err != nil {
		return err
	}
	var ok [1]byte
	if _, err := io.ReadFull(st, ok[:]); err != nil {
		return err
	}
	if ok[0] != 1 {
		return ErrDNSDenied
	}
	return nil
}

// ---- client -----------------------------------------------------------------

// dnsPacketConn carries packets in DNS queries to one or more servers (the
// network's resolvers, or the tunnel server itself) and their answers. From
// dnstt's DNSPacketConn; see there for why it polls the way it does.
type dnsPacketConn struct {
	id     turbotunnel.ClientID
	domain dns.Name
	edns   bool // ask for large answers
	sock   net.PacketConn
	to     []net.Addr
	*turbotunnel.QueuePacketConn

	// How many queries to have on their way. The server can only speak when it is
	// asked, so while it has much to say enough of them have to be under way at any
	// time, also where a resolver loses some; and no more than the way takes, or
	// they queue somewhere and everything gets slow.
	mu     sync.Mutex
	asked  map[uint16]dnsAsked // not answered yet, by their DNS id
	ways   []dnsWay            // one for each of to
	want   int                 // how many short ones, whose answers have the most room
	high   int                 // the most of them lately, while the server had much to say
	full   time.Time           // when it last had
	heard  time.Time           // when the last answer came
	answer chan struct{}       // one came
	resize func(packets int)   // sets KCP's window
	whole  bool                // the server sends packets that fill an answer
	last   time.Time           // when data last came
	again  dnsAgain
	lost   func() // ends the session: the server does not have it any more

	tcp   []chan []byte // for each of to that is asked over TCP, its queries; see dnstcp.go
	lossy chan struct{} // a way loses much
	ctx   context.Context
	stop  context.CancelFunc
	recv  sync.Mutex // for parts
	parts dnsParts
}

// dnsWay is the pace of one of the servers asked. Those of one network can differ
// much: a resolver may take three times as long as its neighbour, or that long only
// for long names.
type dnsWay struct {
	open   int              // queries it has not answered
	most   int              // how many it may have
	delay  [2]time.Duration // from a query to its answer, smoothed; of short names, and of long ones
	least  [2]time.Duration // the shortest seen lately
	cost   time.Duration    // the same for both, with what gets lost: who is asked next goes by it
	cut    time.Time        // when most was last lowered
	credit int              // answers since it was last raised
	came   int              // of the latest queries, how many were answered,
	missed int              // and how many were not, or refused
	silent int              // of those, how many since the last answer
	spared time.Time        // when most was last lowered for that,
	goal   int              // and how far it may go back up at once
	limit  int              // never more than this; 0: not asked any more
	loss   float64          // the share of queries that got no answer at all,
	since  time.Time        // and since then
	got    int              // so many got one
	lossy  chan<- struct{}  // see gone
}

type dnsAsked struct {
	at   time.Time
	to   int // which server
	kind int // dnsShort or dnsLong, see dnsShortName
	late bool
}

const dnsShort, dnsLong = 0, 1

const (
	// How many packets may be on their way for each query that wants to be answered:
	// twice what the answers take, as a lost one holds up the rest until it was sent
	// again. What is beyond that only waits.
	dnsWindowPer, dnsWindowSmall = 2, 6 // one packet to an answer, or three from an older server
	dnsWindowLeast               = 24
	dnsUpWindow                  = 256

	dnsMostStart, dnsMostMin, dnsMostMax = 64, 16, 384
	dnsAskedLost                         = 2 * time.Second
	dnsAskedLate                         = 500 * time.Millisecond // at least, see dnsWay.tally
	dnsSpareEvery, dnsMostSpare          = time.Second, 4
	dnsLinger                            = time.Second
	dnsWantFirst                         = 8
)

// answered notes the answer to a query, with size bytes of data. refused is one that
// only says that the server asked did not do it.
func (c *dnsPacketConn) answered(id uint16, size int, refused bool) {
	now := time.Now()
	c.mu.Lock()
	if q, known := c.asked[id]; known {
		w := &c.ways[q.to]
		if q.late { // counted already
			w.missed = max(w.missed-1, 0)
		}
		w.tally(!refused, now)
		w.gone(refused, now)
		if refused {
			w.open--
			w.cost += (dnsAskedLost - w.cost) / 16
		} else {
			w.answered(q, now, size > 0)
		}
		delete(c.asked, id)
	}
	c.heard = now
	if size > 0 {
		c.last = now
	}
	before := max(c.want, c.high)
	switch {
	case size > dnsPacket(c.domain, false)/2: // not just an acknowledgement
		c.want = min(c.want+2, c.most())
		c.high, c.full = max(c.want, c.high-c.high/16), now
	case size == 0:
		// The server falls silent for a moment when a lost packet holds up the rest, or
		// between the parts of a page. It can go on only if it is still asked, and
		// starting over from nothing each time would take seconds.
		if now.Sub(c.full) > dnsLinger {
			c.high = 0
		}
		c.want = max(c.want-1, min(c.high/2, c.most()))
	}
	high, resize, per := max(c.want, c.high), c.resize, dnsWindowSmall
	if c.whole {
		per = dnsWindowPer
	}
	if len(c.tcp) > 0 && c.tcp[len(c.tcp)-1] != nil {
		per = dnsWindowTCP
	}
	c.mu.Unlock()
	if high/8 != before/8 && resize != nil {
		resize(high * per)
	}
	select {
	case c.answer <- struct{}{}:
	default:
	}
}

func (c *dnsPacketConn) most() (n int) {
	for i := range c.ways {
		n += c.ways[i].most
	}
	return n
}

// gone keeps how many queries get no answer at all, late ones being no loss, and tells
// when that is much and few get one.
func (w *dnsWay) gone(lost bool, now time.Time) {
	w.loss -= w.loss / 32
	if lost {
		w.loss += 1. / 32
	} else {
		w.got++
	}
	took := now.Sub(w.since).Seconds()
	if took < 1 {
		return
	}
	if w.loss > dnsLossMuch && float64(w.got) < dnsFew*took {
		select {
		case w.lossy <- struct{}{}:
		default:
		}
	}
	w.since, w.got = now, 0
}

// tally counts a query as answered or not. Many resolvers take only so many a second:
// the rest they drop or refuse, and some then answer nothing at all for a while. So where
// half is missed, fewer are asked. A good way loses some too, 8.8.8.8 a fifth, and now
// and then all for a moment: of a row of missed ones only the first few count.
func (w *dnsWay) tally(ok bool, now time.Time) {
	switch {
	case ok:
		w.came++
		w.silent = 0
	case w.silent < 4:
		w.missed++
		w.silent++
	default:
		return
	}
	n := w.came + w.missed
	if n < max(w.most, 8) {
		return
	}
	if w.missed*2 > n && now.Sub(w.spared) > dnsSpareEvery {
		w.goal, w.most = w.most*3/4, min(max(w.most/2, dnsMostSpare), w.limit)
		w.spared, w.cut, w.credit = now, now, 0
		w.came, w.missed = 0, 0
		return
	}
	w.came, w.missed = w.came/2, w.missed/2
}

func (w *dnsWay) answered(q dnsAsked, now time.Time, data bool) {
	open := w.open
	d, k := now.Sub(q.at), q.kind
	w.open--
	w.cost += (d - w.cost) / 16
	if !data { // the server may have held it back
		return
	}
	if w.delay[k] == 0 {
		w.delay[k], w.least[k] = d, d
	}
	w.delay[k] += (d - w.delay[k]) / 16
	w.least[k] = min(w.least[k]+(d-w.least[k])/16384, d) // forgets, in case the way has changed
	switch {
	case open < w.most/2: // too few to be what makes them slow
	case w.most >= dnsMostMin && w.delay[k] > w.least[k]*3/2+50*time.Millisecond: // they queue somewhere
		if now.Sub(w.cut) > 2*w.delay[k] { // an earlier cut shows by then
			w.cut, w.most = now, min(max(w.most*7/8, dnsMostMin), w.limit)
		}
	case open < w.most*3/4: // more would not be used
	case w.missed*4 > w.came+w.missed: // it takes no more than this
	case w.most < min(w.goal, w.limit):
		w.most++
	case w.cut.IsZero():
		w.most = min(w.most+1, w.limit)
	default: // near what the way takes
		if w.credit++; w.credit >= 8 {
			w.credit, w.most = 0, min(w.most+1, w.limit)
		}
	}
}

// look reports whether the ways take one more query, whether one should be sent
// even without data, and which server is likely to answer it first.
func (c *dnsPacketConn) look() (free, short bool, to int) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.heard) > dnsAskedLost {
		c.want, c.high = 0, 0 // nothing comes back any more: no use in asking faster
	}
	young, roomy := make([]int, len(c.ways)), 0 // those that are not overdue
	for id, q := range c.asked {
		w := &c.ways[q.to]
		switch age := now.Sub(q.at); {
		case age > dnsAskedLost:
			delete(c.asked, id)
			w.open--
			w.cost += (dnsAskedLost - w.cost) / 16
			if c.heard.After(q.at) { // else the whole line paused
				w.gone(true, now)
			}
			if !q.late {
				w.tally(false, now)
			}
		case !q.late && age > max(3*w.delay[q.kind], dnsAskedLate):
			q.late = true
			c.asked[id] = q
			w.tally(false, now)
		case age < max(w.delay[q.kind]*3/2, 100*time.Millisecond):
			young[q.to]++
			if q.kind == dnsShort {
				roomy++
			}
		}
	}
	var least time.Duration
	for i := range c.ways {
		if w := &c.ways[i]; young[i] < w.most {
			if cost := w.cost * time.Duration(w.open+1); !free || cost < least {
				free, to, least = true, i, cost
			}
		}
	}
	return free, free && roomy < c.want, to
}

func newDNSPacketConn(sock net.PacketConn, to []net.Addr, domain dns.Name, token []byte, small bool) *dnsPacketConn {
	id := dnsClientID(hex.EncodeToString(token), small)
	c := &dnsPacketConn{
		id: id, domain: domain, edns: !small, sock: sock, to: to,
		asked: map[uint16]dnsAsked{}, ways: make([]dnsWay, len(to)), heard: time.Now(),
		answer:          make(chan struct{}, 1),
		QueuePacketConn: turbotunnel.NewQueuePacketConn(id, 0),
		tcp:             make([]chan []byte, len(to)),
		lossy:           make(chan struct{}, 1), parts: dnsParts{},
	}
	c.ctx, c.stop = context.WithCancel(context.Background())
	for i := range c.ways {
		w := &c.ways[i]
		w.most, w.limit, w.cost, w.lossy = dnsMostStart, dnsMostMax, dnsMaxAnswerDelay, c.lossy
	}
	go c.recvLoop()
	go c.sendLoop()
	return c
}

func (c *dnsPacketConn) Close() error {
	_ = c.sock.Close() // ends recvLoop
	c.stop()
	return c.QueuePacketConn.Close()
}

func (c *dnsPacketConn) mtu() int { return dnsNameCapacity(c.domain) - 8 - 1 - dnsPadding - 1 }

// dnsAnswerPayload returns the payload of an answer to a tunnel query, or nil.
func dnsAnswerPayload(resp *dns.Message, domain dns.Name) []byte {
	if resp.Flags&0x8000 == 0 || resp.Rcode() != dns.RcodeNoError || len(resp.Answer) != 1 {
		return nil
	}
	a := resp.Answer[0]
	if _, ok := a.Name.TrimSuffix(domain); !ok || a.Type != dns.RRTypeTXT {
		return nil
	}
	payload, err := dns.DecodeRDataTXT(a.Data)
	if err != nil {
		return nil
	}
	return payload
}

func (c *dnsPacketConn) recvLoop() {
	var buf [4096]byte
	for {
		n, _, err := c.sock.ReadFrom(buf[:])
		if err != nil || !c.receive(buf[:n]) {
			return
		}
	}
}

// receive takes one answer, and reports whether the session goes on.
func (c *dnsPacketConn) receive(answer []byte) bool {
	c.recv.Lock()
	defer c.recv.Unlock()
	resp, err := dns.MessageFromWireFormat(answer)
	if err != nil {
		return true
	}
	payload := dnsAnswerPayload(&resp, c.domain)
	if bytes.Equal(payload, dnsForgotten) {
		c.mu.Lock()
		_, asked := c.asked[resp.ID] // else it may be from anybody
		lost := c.lost
		c.mu.Unlock()
		if !asked {
			return true
		}
		if lost != nil {
			lost()
		}
		return false
	}
	got := 0
	for r := bytes.NewReader(payload); ; {
		var size uint16
		var head uint32
		if binary.Read(r, binary.BigEndian, &size) != nil {
			break
		}
		isPart := size&dnsPartBit != 0
		if isPart && binary.Read(r, binary.BigEndian, &head) != nil {
			break
		}
		p := make([]byte, size&^dnsPartBit)
		if _, err := io.ReadFull(r, p); err != nil {
			break
		}
		got += len(p)
		if isPart {
			if p = c.parts.add(head, p, time.Now()); p == nil {
				continue
			}
		}
		if len(p) > 2*dnsPacket(c.domain, false) {
			c.mu.Lock()
			c.whole = true
			c.mu.Unlock()
		}
		c.again.in(p, time.Now())
		c.QueueIncoming(p, turbotunnel.DummyAddr{})
	}
	c.answered(resp.ID, got, resp.Rcode() != dns.RcodeNoError)
	return true
}

func (c *dnsPacketConn) sendLoop() {
	const every = 20 * time.Millisecond // how often to see whether answers are overdue
	delay := dnsInitPollDelay
	idle := time.Now().Add(delay) // when to ask although nothing is going on
	timer := time.NewTimer(every)
	defer timer.Stop()
	for {
		free, short, to := c.look()
		outgoing := c.OutgoingQueue(turbotunnel.DummyAddr{})
		if !free {
			outgoing = nil // it waits here, where it is in nobody's way
		}
		var p []byte
		select {
		case p = <-outgoing: // a data packet is as good a question as an empty one
		default:
			if short {
				break
			}
			wait := time.Until(idle)
			if !free || c.busy() {
				wait = min(wait, every)
			}
			timer.Reset(max(wait, 0))
			select {
			case p = <-outgoing:
			case <-c.answer:
				continue
			case <-timer.C:
				if time.Now().Before(idle) {
					continue
				}
				if delay = min(2*delay, dnsMaxPollDelay); c.recent() {
					delay = dnsInitPollDelay // more may be on its way, and got lost
				}
				idle = time.Now().Add(delay)
				if !c.send(nil, to) {
					return
				}
				continue
			}
		}
		delay = dnsInitPollDelay
		idle = time.Now().Add(delay)
		if !c.send(p, to) {
			return
		}
	}
}

func (c *dnsPacketConn) busy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.want > 0
}

func (c *dnsPacketConn) recent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Since(c.last) < dnsPollAfter
}

// send asks one query, with the packet p in it or none, and reports whether the
// socket is still open.
func (c *dnsPacketConn) send(p []byte, to int) bool {
	if len(p) > 0 {
		c.again.out(p, time.Now())
	} else {
		p = c.again.next(time.Now())
	}
	name, err := dnsQueryName(c.id, p, c.domain)
	if err != nil {
		return true
	}
	query, err := dnsWire(name, dns.RRTypeTXT, c.edns)
	if err != nil {
		return true
	}
	c.mu.Lock()
	id := binary.BigEndian.Uint16(query)
	for c.asked[id] != (dnsAsked{}) { // taken by one that is still under way
		id++
	}
	binary.BigEndian.PutUint16(query, id)
	if now := time.Now(); len(p) > 0 && now.Sub(c.full) > dnsLinger {
		c.want = max(c.want, dnsWantFirst) // what is asked for now will need answers
	}
	kind := dnsShort
	if dnsNameLen(name) > dnsShortName(c.domain) {
		kind = dnsLong
	}
	c.asked[id] = dnsAsked{at: time.Now(), to: to, kind: kind}
	c.ways[to].open++
	queries, addr := c.tcp[to], c.to[to]
	c.mu.Unlock()
	if queries != nil {
		select {
		case queries <- query:
		default: // counts as lost
		}
		return true
	}
	_, err = c.sock.WriteTo(query, addr)
	return !errors.Is(err, net.ErrClosed)
}

// dnsQueryName encodes packet p (empty for a poll) from client id as a name under
// domain: base32 of id, random padding and the packet, cut into labels.
func dnsQueryName(id turbotunnel.ClientID, p []byte, domain dns.Name) (dns.Name, error) {
	if len(p) >= 224 {
		return nil, errors.New("packet too long for a query")
	}
	var buf bytes.Buffer
	buf.Write(id[:])
	pad := dnsPadding
	if len(p) == 0 {
		pad = dnsPollPadding
	}
	buf.WriteByte(byte(224 + pad))
	_, _ = io.CopyN(&buf, rand.Reader, int64(pad))
	if len(p) > 0 {
		buf.WriteByte(byte(len(p)))
		buf.Write(p)
	}
	encoded := bytes.ToLower([]byte(dnsBase32.EncodeToString(buf.Bytes())))
	var labels [][]byte
	for len(encoded) > 0 {
		n := min(len(encoded), 63)
		labels = append(labels, encoded[:n])
		encoded = encoded[n:]
	}
	return dns.NewName(append(labels, domain...))
}

// dnsWire builds a query for name.
func dnsWire(name dns.Name, rrtype uint16, edns bool) ([]byte, error) {
	var id [2]byte
	_, _ = rand.Read(id[:])
	q := &dns.Message{
		ID: binary.BigEndian.Uint16(id[:]), Flags: 0x0100, // recursion desired
		Question: []dns.Question{{Name: name, Type: rrtype, Class: dns.ClassIN}},
	}
	if edns {
		q.Additional = []dns.RR{{Name: dns.Name{}, Type: dns.RRTypeOPT, Class: dnsBigAsk, Data: []byte{}}}
	}
	return q.WireFormat()
}

// dnsSocket opens a UDP socket for the tunnel's own traffic (marked in VPN
// mode, so that it leaves by the real network and not through the tunnel).
func dnsSocket() (net.PacketConn, error) {
	var lc net.ListenConfig
	lc.Control = socketControl()
	return lc.ListenPacket(context.Background(), "udp", ":0") // both families: a network's resolvers may be IPv6 only
}

// dnsAsk sends one query to a server and returns its answer.
func dnsAsk(ctx context.Context, server net.Addr, name dns.Name, rrtype uint16, edns bool) (*dns.Message, error) {
	b, err := dnsExchange(ctx, server, name, rrtype, edns)
	if err != nil {
		return nil, err
	}
	resp, err := dns.MessageFromWireFormat(b)
	return &resp, err
}

// dnsExchange is dnsAsk that leaves the answer as it came.
func dnsExchange(ctx context.Context, server net.Addr, name dns.Name, rrtype uint16, edns bool) ([]byte, error) {
	sock, err := dnsSocket()
	if err != nil {
		return nil, err
	}
	defer sock.Close()
	query, err := dnsWire(name, rrtype, edns)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(dnsProbeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = sock.SetDeadline(deadline)
	if _, err := sock.WriteTo(query, server); err != nil {
		return nil, err
	}
	var buf [4096]byte
	for {
		n, _, err := sock.ReadFrom(buf[:])
		if err != nil {
			return nil, err
		}
		if resp, err := dns.MessageFromWireFormat(buf[:n]); err == nil && resp.ID == binary.BigEndian.Uint16(query[:2]) && resp.Flags&0x8000 != 0 {
			return buf[:n], nil
		}
	}
}

// dnsProbe reports whether tunnel answers of the given class come back whole
// from server: the tunnel server answers a probe with as much as fits.
func dnsProbe(ctx context.Context, server net.Addr, domain dns.Name, small bool) bool {
	class := "b"
	if small {
		class = "s"
	}
	for try := 0; try < 2 && ctx.Err() == nil; try++ {
		var nonce [8]byte
		_, _ = rand.Read(nonce[:])
		// As long as the longest tunnel query, so that what passes here is
		// what real traffic needs to pass.
		labels := [][]byte{[]byte("p" + class + "-" + hex.EncodeToString(nonce[:]))}
		for room := 253 - 20 - len(domain.String()); room > 1; room -= 64 {
			labels = append(labels, bytes.Repeat([]byte("a"), min(room-1, 63)))
		}
		name, err := dns.NewName(append(labels, domain...))
		if err != nil {
			return false
		}
		resp, err := dnsAsk(ctx, server, name, dns.RRTypeTXT, !small)
		if err != nil {
			continue
		}
		payload := dnsAnswerPayload(resp, domain)
		// Large ones work where small ones come to a question that allows more: the
		// resolver itself asks for no more right now. See dnsPacket.
		return len(payload) >= dnsRoom(dnsSmallAnswer, dnsNameLen(name)) && payload[0] == dnsProbeFill
	}
	return false
}

// dnsServers turns "host" or "host:port" strings into UDP addresses, port 53
// by default.
func dnsServers(list []string) []net.Addr {
	var out []net.Addr
	for _, s := range list {
		if _, _, err := net.SplitHostPort(s); err != nil {
			s = net.JoinHostPort(s, "53")
		}
		if a, err := net.ResolveUDPAddr("udp", s); err == nil && !slices.ContainsFunc(out, func(o net.Addr) bool { return o.String() == a.String() }) {
			out = append(out, a)
		}
	}
	return out
}

// dnsDial connects to the server by the best level of the mode (ModeHTTPS,
// ModeDNS or modeDirect) that this network allows. resolvers are
// the network's DNS servers; own, if not empty, is the server's own address
// (otherwise the access code has it, or it is looked up).
func dnsDial(ctx context.Context, t *dnsTarget, resolvers []net.Addr, own string, mode Mode) (mux, string, error) {
	if own == "" {
		own = t.ip
	}
	if own == "" {
		own = dnsFindServer(ctx, t.domain, resolvers)
	}
	queries := mode == ModeDNS && t.domain != nil // else only straight to the server
	// Straight to the server is many times faster, so that goes first. But on a network
	// that lets nothing but its resolver out it is only silence, so what the resolver
	// carries is found out meanwhile, and once it does the rest has little time left.
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	big, plain := make(chan []net.Addr, 1), make(chan bool, 1)
	server := dnsServers([]string{own})
	if queries {
		go func() {
			good := dnsWorking(ctx, resolvers, t.domain, false)
			if len(good) > 0 {
				time.AfterFunc(dnsHeadStart, cancel)
			}
			big <- good
		}()
		go func() { plain <- own != "" && len(server) == 1 && dnsProbe(dctx, server[0], t.domain, false) }()
	}
	var tried []string
	if own != "" {
		m, level, err := directDial(dctx, t, own, mode)
		if err == nil || errors.Is(err, ErrDNSDenied) {
			return m, level, err
		}
		tried = append(tried, LevelPort53)
	}
	if !queries {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if own == "" {
			return nil, "", errors.New("the server's address could not be looked up")
		}
		return nil, "", errors.New("this network does not let connections to the server through, or the server is down")
	}
	try := func(level string, to []net.Addr) (mux, error) {
		tried = append(tried, level)
		if len(to) == 0 {
			return nil, errors.New("no answer")
		}
		return dnsDialKCP(ctx, t, to, level == LevelSmall)
	}
	select {
	case <-dctx.Done():
	case ok := <-plain:
		plain <- ok
	}
	if own != "" {
		var to []net.Addr
		if len(plain) > 0 && <-plain {
			to = server
		}
		if m, err := try(LevelDirectDNS, to); err == nil || errors.Is(err, ErrDNSDenied) {
			return m, LevelDirectDNS, err
		}
	}
	good := <-big
	if len(good) > 0 {
		if m, err := try(LevelResolver, good); err == nil || errors.Is(err, ErrDNSDenied) {
			return m, LevelResolver, err
		}
	}
	// Perhaps the full answers just got lost: ask for them once more, beside the small ones.
	go func() { big <- dnsWorking(ctx, resolvers, t.domain, false) }()
	few := dnsWorking(ctx, resolvers, t.domain, true)
	if again := <-big; len(good) == 0 {
		if m, err := try(LevelResolver, again); err == nil || errors.Is(err, ErrDNSDenied) {
			return m, LevelResolver, err
		}
	}
	if m, err := try(LevelSmall, few); err == nil || errors.Is(err, ErrDNSDenied) {
		return m, LevelSmall, err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if len(resolvers) == 0 && own == "" {
		return nil, "", errors.New("no DNS server is known on this network")
	}
	return nil, "", fmt.Errorf("no way through (tried %s)", strings.Join(tried, ", "))
}

// dnsFindServer asks the resolvers for the tunnel domain's own address, which
// the tunnel server answers with its public address.
func dnsFindServer(ctx context.Context, domain dns.Name, resolvers []net.Addr) string {
	found := make(chan string, len(resolvers))
	for _, r := range resolvers {
		go func() {
			resp, err := dnsAsk(ctx, r, domain, 1, false)
			if err != nil { // lost, or the resolver has to look it up first, which can take longer
				resp, err = dnsAsk(ctx, r, domain, 1, false)
			}
			if err == nil {
				for _, a := range resp.Answer {
					if a.Type == 1 && len(a.Data) == 4 {
						found <- net.IP(a.Data).String()
						return
					}
				}
			}
			found <- ""
		}()
	}
	for range resolvers {
		if a := <-found; a != "" {
			return a
		}
	}
	return ""
}

// directDial connects straight to the server: by QUIC and by TLS over TCP on
// port 443, where a network that lets web pages through usually lets both out,
// and by QUIC on port 53, as far as mode has them. Each way gets a head start over
// the next, less good one, and the first to get through is used. A port in own is
// used for all.
func directDial(ctx context.Context, t *dnsTarget, own string, mode Mode) (mux, string, error) {
	ctx, cancel := context.WithTimeout(ctx, directTimeout)
	defer cancel()
	type way struct {
		level string
		dial  func(context.Context, *dnsTarget, string) (mux, error)
		addr  string
	}
	web, port53 := own, own
	if _, _, err := net.SplitHostPort(own); err != nil {
		web, port53 = net.JoinHostPort(own, directPort), net.JoinHostPort(own, "53")
	}
	ways := []way{{LevelDirect, dnsDialQUIC, web}, {LevelTCP, dnsDialTCP, web}, {LevelPort53, dnsDialQUIC, port53}}
	switch mode {
	case ModeHTTPS:
		ways = ways[:2]
	case ModeDNS:
		ways = ways[2:]
	}
	type result struct {
		m     mux
		level string
		err   error
	}
	results := make(chan result, len(ways))
	var err error
	for next, running := 0, 0; next < len(ways) || running > 0; {
		var headStart <-chan time.Time
		if next < len(ways) {
			w := ways[next]
			go func() {
				m, err := w.dial(ctx, t, w.addr)
				results <- result{m, w.level, err}
			}()
			next++
			running++
		}
		if next < len(ways) {
			headStart = time.After(directHeadStart)
		}
		select {
		case <-headStart:
			continue
		case r := <-results:
			running--
			err = r.err
			if err != nil && !errors.Is(err, ErrDNSDenied) {
				continue // the next one starts at once
			}
			go func() { // the slower ones end with ctx, or got through too late
				for range running {
					if late := <-results; late.m != nil {
						late.m.Close()
					}
				}
			}()
			return r.m, r.level, err
		}
	}
	return nil, "", err
}

// dnsWorking returns the resolvers that carry tunnel answers of the class.
func dnsWorking(ctx context.Context, resolvers []net.Addr, domain dns.Name, small bool) []net.Addr {
	ok := make([]bool, len(resolvers))
	var wg sync.WaitGroup
	for i, r := range resolvers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok[i] = dnsProbe(ctx, r, domain, small)
		}()
	}
	wg.Wait()
	var good []net.Addr
	for i, r := range resolvers {
		if ok[i] {
			good = append(good, r)
		}
	}
	return good
}

// dnsDialQUIC and dnsDialTCP connect and log in to the server at addr. ctx is for
// that only: the session outlives it.
func dnsDialQUIC(ctx context.Context, t *dnsTarget, addr string) (mux, error) {
	server, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, err
	}
	sock, err := dnsSocket()
	if err != nil {
		return nil, err
	}
	tr := &quic.Transport{Conn: sock}
	conn, err := tr.Dial(ctx, server, t.clientTLS(alpn), directQUICConf)
	if err != nil {
		tr.Close()
		sock.Close()
		return nil, err
	}
	setCongestion(conn)
	m := quicMux{tr, conn}
	go func() { <-m.Done(); sock.Close() }()
	return dnsLoginBy(ctx, m, t.token)
}

func dnsDialTCP(ctx context.Context, t *dnsTarget, addr string) (mux, error) {
	m, err := dnsDialTCPBy(ctx, t, addr, webDial)
	if errors.Is(err, errOldServer) { // up to 0.1.8
		m, err = dnsDialTCPBy(ctx, t, addr, func(conn net.Conn, t *dnsTarget) (mux, error) {
			m, err := dnsStack(conn, func(c net.Conn) *tls.Conn { return tls.Client(c, t.clientTLS(alpnTCP)) }, true)
			if err != nil {
				return nil, err
			}
			return dnsLoginBy(ctx, m, t.token)
		})
	}
	return m, err
}

func dnsDialTCPBy(ctx context.Context, t *dnsTarget, addr string, login func(net.Conn, *dnsTarget) (mux, error)) (mux, error) {
	conn, err := (&net.Dialer{Control: socketControl()}).DialContext(ctx, "tcp4", addr)
	if err != nil {
		return nil, err
	}
	if raw, err := conn.(*net.TCPConn).SyscallConn(); err == nil {
		_ = raw.Control(tuneTCP)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	m, err := login(conn, t)
	if err != nil {
		stop()
		conn.Close()
		return nil, err
	}
	if !stop() {
		m.Close()
		return nil, ctx.Err()
	}
	return m, nil
}

// dnsLoginBy logs in on m before ctx ends, or closes it.
func dnsLoginBy(ctx context.Context, m mux, token []byte) (mux, error) {
	stop := context.AfterFunc(ctx, func() { m.Close() })
	err := dnsLogin(m, token)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

func dnsDialKCP(ctx context.Context, t *dnsTarget, to []net.Addr, small bool) (mux, error) {
	sock, err := dnsSocket()
	if err != nil {
		return nil, err
	}
	pc := newDNSPacketConn(sock, to, t.domain, t.token, small)
	if pc.mtu() < 80 {
		pc.Close()
		return nil, errors.New("the domain name is too long to carry data")
	}
	conn, err := kcp.NewConn2(turbotunnel.DummyAddr{}, nil, 0, 0, pc)
	if err != nil {
		pc.Close()
		return nil, err
	}
	dnsTuneKCP(conn, pc.mtu())
	window := func(packets int) { conn.SetWindowSize(dnsUpWindow, max(packets, dnsWindowLeast)) }
	window(0)
	pc.mu.Lock()
	pc.resize = window
	pc.lost = func() { conn.Close(); pc.Close() }
	pc.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { conn.Close(); pc.Close() }) // a stop request also ends the handshake
	m, err := dnsStack(conn, func(c net.Conn) *tls.Conn { return tls.Client(c, t.clientTLS(alpn)) }, true)
	if err == nil {
		err = dnsLogin(m, t.token)
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if m != nil {
			m.Close()
		}
		conn.Close()
		pc.Close()
		return nil, err
	}
	go func() { <-m.Done(); conn.Close(); pc.Close() }()
	go pc.useTCP(m)
	return m, nil
}

// ---- setup helpers ----------------------------------------------------------

// PublicIP finds this machine's public IPv4 address, or returns "". It asks
// Google's name servers, which answer one particular name with the address the
// question came from: a single DNS query, no web service.
func PublicIP(ctx context.Context) string {
	name, _ := dns.ParseName("o-o.myaddr.l.google.com")
	for _, ns := range []string{"216.239.32.10", "216.239.34.10"} {
		resp, err := dnsAsk(ctx, &net.UDPAddr{IP: net.ParseIP(ns), Port: 53}, name, dns.RRTypeTXT, false)
		if err != nil {
			continue
		}
		for _, a := range resp.Answer {
			if txt, err := dns.DecodeRDataTXT(a.Data); err == nil {
				if ip, err := netip.ParseAddr(string(txt)); err == nil && ip.Is4() {
					return ip.String()
				}
			}
		}
	}
	// Failing that, the address this machine reaches the internet from.
	if c, err := net.Dial("udp4", "192.0.2.1:53"); err == nil {
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).IP.String()
	}
	return ""
}

// publicResolvers is who CheckDNS asks for the view from the internet.
var publicResolvers = []string{"1.1.1.1", "8.8.8.8", "9.9.9.9"}

// Taken is what other programs on the server's machine have of what it needs: the
// name of the one that uses each port, and the firewall rule that sends what
// comes in on UDP port 53 to another. "" where there is none, or none known.
type Taken struct{ TCP443, UDP443, UDP53, Rule53 string }

// CheckDNS tests a running server's ways in for access codes, the DNS tunnel the
// way a client far away would use it, and explains what it finds, one line per
// finding. ok is whether every way the server offers works, and badRecords that
// the domain's two DNS records are, or may be, why not.
func (c *ServerConfig) CheckDNS(ctx context.Context, taken Taken) (ok bool, report []string, badRecords bool) {
	d := c.DNS
	say := func(good bool, format string, a ...any) {
		mark := "  ✅ "
		if !good {
			mark = "  ❌ "
		}
		report = append(report, mark+fmt.Sprintf(format, a...))
	}
	// 1. HTTPS, from this machine: from outside only a client can tell.
	self := &dnsTarget{ip: d.IP, pin: dnsPin(d.Cert)}
	https := true
	who := func(program string) string {
		if program == "" {
			return "another program"
		}
		return program
	}
	quicAnswers := func(addr string) bool {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		conn, err := quic.DialAddr(ctx, addr, self.clientTLS(alpn), directQUICConf)
		if err == nil {
			_ = conn.CloseWithError(0, "")
		}
		return err == nil
	}
	if c.Offers(WayHTTPS) {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp4", "127.0.0.1"+DirectListenAddr, self.clientTLS(alpnTCP))
		if https = err == nil; https {
			conn.Close()
			if quicAnswers("127.0.0.1" + DirectListenAddr) {
				say(true, "HTTPS: the server answers on port 443 of this machine.")
			} else {
				say(true, "HTTPS: the server answers on TCP port 443 of this machine. UDP port 443 is used by %s; it would be faster still, but is not needed.", who(taken.UDP443))
			}
		} else if taken.TCP443 != "" {
			say(false, "HTTPS: %s uses TCP port 443 of this machine, so this server cannot have it. Move that program to another port, or turn HTTPS off here with: sudo fresta server setup", taken.TCP443)
		} else {
			say(false, "HTTPS: the server does not answer on port 443 of this machine. Is it running (systemctl status fresta)?")
		}
	}
	if !c.Offers(WayDNS) {
		return https, report, false
	}
	noPort53 := func() {
		if taken.UDP53 != "" {
			say(false, "DNS: %s uses UDP port 53 of this machine, so this server cannot have it. Turn that program off, or DNS off here with: sudo fresta server setup", taken.UDP53)
		} else {
			say(false, "DNS: the server does not answer on UDP port 53 of this machine. Is it running (systemctl status fresta)?")
		}
	}
	if d.Domain == "" {
		for _, addr := range DNSListenAddrs() {
			if quicAnswers(addr) {
				say(true, "DNS: the server answers on UDP port 53 of this machine. Without a domain name this only helps on networks that let that port through.")
				return https, report, false
			}
		}
		noPort53()
		return false, report, false
	}
	domain, err := dns.ParseName(d.Domain)
	if err != nil {
		return false, append(report, err.Error()), false
	}
	// 2. Is it answering DNS? Asked on its own addresses.
	running := false
	for _, addr := range DNSListenAddrs() {
		running = running || dnsProbe(ctx, dnsServers([]string{addr})[0], domain, false)
	}
	if !running {
		noPort53()
		return false, report, false
	}
	say(true, "DNS: the server answers on UDP port 53 of this machine.")
	// 3. Are the records there?
	ask := func(server, name string, t dnsmessage.Type) (*dnsmessage.Message, error) {
		return dnsLookup(ctx, server, name, t)
	}
	known, wrong := d.checkRecords(ask, say)
	if wrong {
		return false, append(report, "  A new or changed record can take some minutes to show up here."), true
	}
	// 4. Does the world get through to here? Asked through public resolvers.
	unseen := 0
	for _, resolver := range publicResolvers {
		if dnsProbe(ctx, dnsServers([]string{resolver})[0], domain, false) {
			say(true, "DNS: questions about %s reach this server from the internet (asked through %s).", d.Domain, resolver)
			return https, report, false
		}
		// One that knows the records and gets no answer from here says so with
		// another error than one that has not seen them yet.
		if m, err := ask(resolver, d.Domain, dnsmessage.TypeA); err == nil && (m.RCode == dnsmessage.RCodeNameError || m.RCode == dnsmessage.RCodeSuccess && len(m.Answers) == 0) {
			unseen++
		}
	}
	switch {
	case taken.Rule53 != "":
		say(false, "DNS: questions from the internet do not get to this server, because a firewall rule of this machine sends UDP port 53 to another program. Remove port 53 from that rule, in the program that made it: %s", taken.Rule53)
		return false, report, false
	case !known:
		say(false, "DNS: questions about %s do not arrive here. Either its two DNS records are not right, or a firewall blocks UDP port 53 on the way in.", d.Domain)
	case unseen == len(publicResolvers):
		say(false, "DNS: the records are right, but so new that the internet does not know them yet. Nothing to do but wait: from a minute to an hour.")
	default:
		say(false, "DNS: the records are right, but questions from the internet do not get through to this server. A firewall blocks UDP port 53 on the way in: open it in the control panel of your hosting company (under firewall or security group). If there is none, look for one on this machine. If you changed the records less than an hour ago, wait that long first.")
	}
	return false, report, !known
}

// checkRecords looks the domain's two DNS records up where the owner puts them,
// at the name servers of the domain they bought: no cache there that remembers how
// it was before. known is false if that did not work out, and then nothing is said.
func (d *DNSConfig) checkRecords(ask func(server, name string, t dnsmessage.Type) (*dnsmessage.Message, error), say func(good bool, format string, a ...any)) (known, wrong bool) {
	same := func(a dnsmessage.Name, b string) bool {
		return strings.EqualFold(strings.TrimSuffix(a.String(), "."), b)
	}
	resolve := func(name string, t dnsmessage.Type) *dnsmessage.Message {
		for _, r := range publicResolvers {
			if m, err := ask(r, name, t); err == nil && (m.RCode == dnsmessage.RCodeSuccess || m.RCode == dnsmessage.RCodeNameError) {
				return m
			}
		}
		return new(dnsmessage.Message)
	}
	zone := resolve(d.Registered(), dnsmessage.TypeNS)
	if zone.RCode == dnsmessage.RCodeNameError {
		say(false, "DNS: the domain %s does not exist on the internet. Is it spelled right, paid for and active?", d.Registered())
		return true, true
	}
	for _, rr := range zone.Answers {
		host, ok := rr.Body.(*dnsmessage.NSResource)
		if !ok {
			continue
		}
		for _, addr := range resolve(strings.TrimSuffix(host.NS.String(), "."), dnsmessage.TypeA).Answers {
			ip, ok := addr.Body.(*dnsmessage.AResource)
			if !ok {
				continue
			}
			server := netip.AddrFrom4(ip.A).String()
			a, err1 := ask(server, d.NSName(), dnsmessage.TypeA)
			ns, err2 := ask(server, d.Domain, dnsmessage.TypeNS)
			if err1 != nil || err2 != nil || a.RCode == dnsmessage.RCodeRefused || ns.RCode == dnsmessage.RCodeRefused {
				continue
			}
			var ips, names []string
			for _, rr := range a.Answers {
				if r, ok := rr.Body.(*dnsmessage.AResource); ok {
					ips = append(ips, netip.AddrFrom4(r.A).String())
				}
			}
			for _, rr := range append(ns.Answers, ns.Authorities...) {
				r, ok := rr.Body.(*dnsmessage.NSResource)
				if !ok {
					continue
				}
				if !same(rr.Header.Name, d.Domain) {
					if !same(rr.Header.Name, d.Registered()) {
						return false, false // a part of the domain is kept elsewhere
					}
					continue
				}
				names = append(names, strings.ToLower(strings.TrimSuffix(r.NS.String(), ".")))
			}
			good := d.checkRecord(say, "A", d.NSName(), ips, d.IP)
			good = d.checkRecord(say, "NS", d.Domain, names, d.NSName()) && good
			return true, !good
		}
	}
	return false, false
}

// checkRecord compares the values a DNS record has with the one it should have.
func (d *DNSConfig) checkRecord(say func(good bool, format string, a ...any), kind, name string, got []string, want string) bool {
	switch {
	case len(got) == 0:
		say(false, "DNS: the %s record %s, with the value %s, is missing.", kind, name, want)
	case !slices.Contains(got, want):
		say(false, "DNS: the %s record %s has the value %s. Change it to %s.", kind, name, strings.Join(got, " and "), want)
	case len(got) > 1:
		say(false, "DNS: there are several %s records %s (%s). Keep only the one with the value %s.", kind, name, strings.Join(got, ", "), want)
	default:
		say(true, "DNS: the %s record %s is right.", kind, name)
		return true
	}
	return false
}

// dnsLookup asks the server at an address one question.
func dnsLookup(ctx context.Context, server, name string, t dnsmessage.Type) (*dnsmessage.Message, error) {
	n, err := dns.ParseName(name)
	if err != nil {
		return nil, err
	}
	b, err := dnsExchange(ctx, dnsServers([]string{server})[0], n, uint16(t), false)
	if err != nil {
		return nil, err
	}
	m := new(dnsmessage.Message)
	return m, m.Unpack(b)
}
