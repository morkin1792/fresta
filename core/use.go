package core

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/publicsuffix"
)

// What the tunnel's data went to: which app, and which site. Only where somebody
// looks at it (the Android app), and here in memory alone: the sites are a browsing
// history, which the app keeps until its user clears it, and nobody else.

// Who a flow is for, where that is not an app with a number of its own.
const (
	UseNobody   = -1 // not counted: the tunnel's own, such as a speed test
	UseShared   = -2 // another device, by the proxies or the hotspot
	UseOtherVPN = -3 // another VPN app that runs through the tunnel
	UseNames    = -4 // name lookups, which the system does for every app
	UseUnknown  = -5 // an app, but which one could not be found out
)

// User is an app, or with UseShared a device, by its address if that is known.
type User struct {
	App    int
	Device netip.Addr
}

func (u User) String() string {
	if u.Device.IsValid() {
		return fmt.Sprintf("%d@%s", u.App, u.Device)
	}
	return strconv.Itoa(u.App)
}

// deviceUser is the user behind a connection to a proxy whose use counts as that of app.
func deviceUser(app int, remote string) User {
	if from, err := netip.ParseAddrPort(remote); err == nil && app == UseShared {
		return User{app, from.Addr().Unmap()}
	}
	return User{App: app}
}

// Use is how much one app or device used, in all or on one site.
type Use struct {
	User
	Site     string
	Down, Up int64
	// For a site: when its user last began to talk to it, after it had been quiet for a
	// while, and when they last talked. Both since this program began.
	Began, Last time.Duration
}

type useCount struct{ down, up, began, last atomic.Int64 }

// useQuiet is how long a site says nothing before what comes next is a new visit.
const useQuiet = 10 * time.Second

var useStart = time.Now()

// talk notes that the site is in use now.
func (n *useCount) talk() {
	now := int64(time.Since(useStart))
	if now-n.last.Swap(now) > int64(useQuiet) {
		n.began.Store(now)
	}
}

type useTable struct {
	mu    sync.Mutex
	apps  map[User]*useCount
	sites map[useSite]*useCount
}

type useSite struct {
	who  User
	name string
}

// These bound the memory it takes. Past the first, the site that has been quiet the
// longest makes room; past the second, devices are no longer told apart.
const (
	useSites   = 500
	useDevices = 100
)

func (t *useTable) app(who User) *useCount {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.apps == nil {
		t.apps = map[User]*useCount{}
	}
	if t.apps[who] == nil {
		t.apps[who] = new(useCount)
	}
	return t.apps[who]
}

// known is who, without the device where there are too many of them.
func (t *useTable) known(who User) User {
	if !who.Device.IsValid() {
		return who
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	devices := 0
	for u := range t.apps {
		if u.Device.IsValid() {
			devices++
		}
	}
	if t.apps[who] == nil && devices >= useDevices {
		who.Device = netip.Addr{}
	}
	return who
}

func (t *useTable) site(who User, host string) *useCount {
	at := useSite{who, siteName(host)}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sites == nil {
		t.sites = map[useSite]*useCount{}
	}
	if t.sites[at] == nil && len(t.sites) >= useSites {
		// ponytail: if a connection to that site is still open and wakes up, what it
		// carries then is missing from the list of sites (not from the app's figure).
		var oldest useSite
		last := int64(math.MaxInt64)
		for s, n := range t.sites {
			if l := n.last.Load(); l < last {
				oldest, last = s, l
			}
		}
		delete(t.sites, oldest)
	}
	if t.sites[at] == nil {
		n, now := new(useCount), int64(time.Since(useStart))
		n.began.Store(now)
		n.last.Store(now)
		t.sites[at] = n
	}
	return t.sites[at]
}

// Used returns the use per app, the most first, and per app and site, in the order
// they began, since the client was made.
func (c *Client) Used() (apps, sites []Use) {
	t := &c.used
	t.mu.Lock()
	defer t.mu.Unlock()
	for who, n := range t.apps {
		apps = append(apps, Use{User: who, Down: n.down.Load(), Up: n.up.Load()})
	}
	for at, n := range t.sites {
		sites = append(sites, Use{User: at.who, Site: at.name, Down: n.down.Load(), Up: n.up.Load(), Began: time.Duration(n.began.Load()), Last: time.Duration(n.last.Load())})
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Down+apps[i].Up > apps[j].Down+apps[j].Up })
	sort.Slice(sites, func(i, j int) bool { return sites[i].Began < sites[j].Began })
	return apps, sites
}

// siteName shortens a host to the part that somebody registered: a site spreads
// over many hosts.
func siteName(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if _, err := netip.ParseAddr(host); err == nil {
		return host
	}
	if name, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return name
	}
	return host
}

// resolvers are the name servers that the phone's apps get from the tunnel. Browsers ask
// them by HTTPS too, before each page: no site anybody visits.
var resolvers = map[string]bool{"cloudflare-dns.com": true, "one.one": true, "dns.google": true,
	"1.1.1.1": true, "1.0.0.1": true, "8.8.8.8": true, "8.8.4.4": true}

// useMeter counts one flow.
type useMeter struct {
	table *useTable
	who   User
	app   *useCount
	site  atomic.Pointer[useCount] // nil until it is known
	early useCount                 // what came before that
	host  string                   // where the flow goes, as the app said it

	mu    sync.Mutex // the flow may be closed while it still sends
	first []byte     // what it sent, while looking for the site's name in it
}

func (t *useTable) flow(who User, addr string) *useMeter {
	host, port, _ := net.SplitHostPort(addr)
	who = t.known(who)
	m := &useMeter{table: t, who: who, app: t.app(who), host: host}
	if who.App == UseNames {
		m.site.Store(new(useCount)) // the name server is no site anybody visits
		return m
	}
	if _, err := netip.ParseAddr(host); err != nil || port != "443" && port != "80" {
		m.name(host)
	}
	return m
}

// name settles which site it is. The caller holds mu, or is the only one there.
func (m *useMeter) name(host string) {
	if host == "" {
		host = m.host
	}
	if resolvers[siteName(host)] {
		m.site.Store(new(useCount))
		m.first = nil
		return
	}
	n := m.table.site(m.who, host)
	down, up := m.early.down.Swap(0), m.early.up.Swap(0)
	n.down.Add(down)
	n.up.Add(up)
	if down+up > 0 {
		n.talk()
	}
	m.site.Store(n)
	m.first = nil
}

func (m *useMeter) down(n int) {
	if n <= 0 {
		return // the end of the flow is no use of the site
	}
	m.app.down.Add(int64(n))
	if s := m.site.Load(); s != nil {
		s.down.Add(int64(n))
		s.talk()
	} else {
		m.early.down.Add(int64(n))
	}
}

// up is told what the app sends. Its first bytes name the site it talks to.
func (m *useMeter) up(p []byte) {
	if len(p) == 0 {
		return
	}
	m.app.up.Add(int64(len(p)))
	if s := m.site.Load(); s != nil { // as for almost all of it
		s.up.Add(int64(len(p)))
		s.talk()
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.site.Load(); s != nil {
		s.up.Add(int64(len(p)))
		return
	}
	m.early.up.Add(int64(len(p)))
	m.first = append(m.first, p...)
	if host, done := helloName(m.first); done || len(m.first) > 16<<10 {
		m.name(host)
	}
}

func (m *useMeter) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.site.Load() == nil {
		m.name("")
	}
}

// helloName finds the host that a TLS or HTTP client names first. done is false
// while more of what it sends is needed.
func helloName(sent []byte) (host string, done bool) {
	var err error
	if len(sent) > 0 && sent[0] == 0x16 { // a TLS handshake
		err = tls.Server(readOnly{Reader: bytes.NewReader(sent)}, &tls.Config{
			GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				host = h.ServerName
				return nil, errors.New("that is all")
			},
		}).Handshake()
	} else {
		var r *http.Request
		if r, err = http.ReadRequest(bufio.NewReader(bytes.NewReader(sent))); err == nil {
			host, _, _ = strings.Cut(r.Host, ":")
		}
	}
	return host, !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)
}

// readOnly is a connection that only has what was read from it already.
type readOnly struct {
	io.Reader
	net.Conn
}

func (r readOnly) Read(p []byte) (int, error)     { return r.Reader.Read(p) }
func (readOnly) Write(p []byte) (int, error)      { return len(p), nil }
func (readOnly) Close() error                     { return nil }
func (readOnly) SetWriteDeadline(time.Time) error { return nil }
