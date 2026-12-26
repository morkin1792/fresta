package core

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// What was found when all of the code was reviewed before its first release.

// at is a list of addresses that stays the same, for ServeDNS.
func at(addrs ...string) func() []string { return func() []string { return addrs } }

// codeServer runs a server for access codes on a free address of this machine.
func codeServer(t *testing.T) (addr, code string) {
	t.Helper()
	addr, code, _ = codeServerFor(t, "ana")
	return addr, code
}

// codeServerFor is codeServer with the name of who has the code; path is the
// server's configuration.
func codeServerFor(t *testing.T, name string) (addr, code, path string) {
	t.Helper()
	path = t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	_ = cfg.SetupDNS("", "127.0.0.1")
	code, err := testClient(cfg, name)
	if err != nil || cfg.Save(path) != nil {
		t.Fatal("setup:", err)
	}
	for addr == "" { // a port that is free for both
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if u, err := net.ListenPacket("udp4", l.Addr().String()); err == nil {
			addr = l.Addr().String()
			u.Close()
		}
		l.Close()
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() { _ = sv.ServeDNS(ctx, at(), []string{addr}, func(_ []string, failed error) { ready <- failed }) }()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	return addr, code, path
}

// A flow that ends before its time must not look complete to the other side.
func TestAbortedFlow(t *testing.T) {
	cm, sm := emuMux(t, 50, 0, 5*time.Millisecond)
	for _, whole := range []bool{true, false} {
		go func() {
			st, err := sm.Accept()
			if err != nil {
				return
			}
			_, _ = io.ReadFull(st, make([]byte, 1))
			_, _ = st.Write([]byte("half of it"))
			if whole {
				closeWrite(st)
			}
			st.Close()
		}()
		st, err := cm.Open()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = st.Write([]byte{1})
		_ = st.SetReadDeadline(time.Now().Add(10 * time.Second))
		got, err := io.ReadAll(st)
		if whole && (err != nil || string(got) != "half of it") {
			t.Errorf("a whole answer: %q, %v", got, err)
		}
		if !whole && (err == nil || errors.Is(err, context.DeadlineExceeded)) {
			t.Errorf("an aborted answer looks complete: %q, %v", got, err)
		}
		st.Close()
	}
}

// A code the server refused says nothing about the next way that is tried.
func TestRefusedCodeIsForgotten(t *testing.T) {
	addr, code := codeServer(t)
	c := NewClient(nil, "")
	c.DNSDirect = addr
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	host, _, _ := strings.Cut(code, "/")
	bad := code[:len(host)+1] + strings.Map(func(r rune) rune {
		if r == 'a' {
			return 'b'
		}
		return 'a'
	}, code[len(host)+1:len(host)+9]) + code[len(host)+9:]
	if err := c.SetDNS(bad); err != nil {
		t.Fatal(err)
	}
	if err := c.Run(ctx, ModeHTTPS); !errors.Is(err, ErrDNSDenied) {
		t.Fatalf("another code: %v", err)
	}
	_ = c.SetDNS(code)
	up := make(chan struct{}, 4)
	c.OnState = func(state, _ string) {
		if state == "up" {
			up <- struct{}{}
		}
	}
	ended := make(chan error, 1)
	go func() { ended <- c.Run(ctx, ModeHTTPS) }()
	for range 2 { // the second time after the network changed
		select {
		case <-up:
			c.NetworkChanged()
		case err := <-ended:
			t.Fatalf("ended: %v", err)
		}
	}
}

// A port that is taken, or an address that is not there yet, is tried again.
func TestServeDNSTriesAgain(t *testing.T) {
	defer func(d time.Duration) { portRetry = d }(portRetry)
	portRetry = 50 * time.Millisecond
	busy, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	taken := busy.LocalAddr().String()
	other, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	late := other.LocalAddr().String()
	other.Close()
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	_ = cfg.SetupDNS("t.example.com", "127.0.0.1")
	_ = cfg.Save(path)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var addrs []string // the machine has none at first
	listen := func() []string { mu.Lock(); defer mu.Unlock(); return addrs }
	serving := make(chan string, 4)
	go func() {
		_ = sv.ServeDNS(ctx, listen, []string{taken}, func(list []string, _ error) { serving <- strings.Join(list, " ") })
	}()
	next := func(want string) {
		t.Helper()
		select {
		case got := <-serving:
			if got != want {
				t.Fatalf("serving %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("still not serving %q", want)
		}
	}
	next("TCP " + taken)
	busy.Close()
	next("TCP " + taken + " UDP " + taken)
	mu.Lock()
	addrs = []string{late}
	mu.Unlock()
	next("TCP " + taken + " UDP " + taken + " UDP " + late)
}

// tiredListener fails now and then, as one does without file descriptors left.
type tiredListener struct {
	net.Listener
	fail int
}

func (l *tiredListener) Accept() (net.Conn, error) {
	if l.fail--; l.fail >= 0 {
		return nil, &net.OpError{Op: "accept", Err: syscall.EMFILE}
	}
	return l.Listener.Accept()
}

func TestSOCKSGoesOn(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = NewClient(nil, "").ServeSOCKS(ctx, LocalOnly(&tiredListener{l, 2})) }()
	conn, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = conn.Write([]byte{5, 1, 0})
	if _, err := io.ReadFull(conn, make([]byte, 2)); err != nil {
		t.Fatalf("the proxy is gone: %v", err)
	}
}

// loopMux is a tunnel whose far end is this machine, for the proxies.
type loopMux struct{ mux }

func (loopMux) Open() (net.Conn, error) {
	near, far := net.Pipe()
	go func() {
		_, addr, err := readHeader(far)
		if err != nil {
			return
		}
		c, err := net.Dial("tcp", addr)
		if err != nil {
			far.Close()
			return
		}
		pipe(far, c)
	}()
	return near, nil
}
func (loopMux) Done() <-chan struct{} { return nil }

// What a page sends bit by bit has to arrive that way, and what is said to the
// proxy itself must not be passed on.
func TestHTTPProxy(t *testing.T) {
	more := make(chan struct{})
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s|%s|%s|%s\n", r.URL.RawQuery, r.Header.Get("X-Hop"), r.Header.Get("Proxy-Authorization"), r.Header.Get("X-Forwarded-For"))
		w.(http.Flusher).Flush()
		<-more
	}))
	defer site.Close()
	defer close(more)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := NewClient(nil, "")
	c.setMux(loopMux{}, nil)
	go func() { _ = c.ServeHTTPProxyFor(UseShared, ctx, l) }()
	proxy, _ := url.Parse("http://user:pass@" + l.Addr().String())
	req, _ := http.NewRequest("GET", site.URL+"/?a=1;b=2", nil)
	req.Header.Set("Connection", "X-Hop")
	req.Header.Set("X-Hop", "for the proxy")
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != "a=1;b=2|||\n" {
		t.Fatalf("got %q, %v", line, err)
	}
	if apps, _ := c.Used(); len(apps) != 1 || apps[0].User.String() != "-2@127.0.0.1" {
		t.Fatalf("the use is not that device's: %+v", apps)
	}
}

// Without its login to WhatsApp a client goes on with the access code, and says so.
func TestAutoWithoutTheLogin(t *testing.T) {
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{}
	_ = cfg.SetupDNS("t.example.com", "127.0.0.1")
	code, err := testClient(cfg, "ana")
	if err != nil || cfg.Save(path) != nil {
		t.Fatal("setup:", err)
	}
	u, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	addr := u.LocalAddr().String()
	u.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	sv, err := NewServer(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() { _ = sv.ServeDNS(ctx, at(addr), nil, func(_ []string, failed error) { ready <- failed }) }()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, t.TempDir()+"/client.db", zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	close(s.unlinked) // as WhatsApp's answer to a login that has expired
	c := NewClient(s, "")
	_ = c.SetDNS(code)
	c.DNSDirect = "127.0.0.1:9" // only the resolver gets through
	c.SetResolvers([]string{addr})
	states := make(chan string, 20)
	c.OnState = func(state, detail string) { states <- state + " " + detail }
	ended := make(chan error, 1)
	go func() { ended <- c.RunAuto(ctx, true) }()
	said := false
	for {
		select {
		case state := <-states:
			said = said || state == "notice unlinked"
			if state == "up dns" {
				if !said {
					t.Fatal("nobody was told")
				}
				return
			}
		case err := <-ended:
			t.Fatalf("ended: %v", err)
		}
	}
}

// A login that is only a reserve is used now and then, or WhatsApp removes it.
func TestStayLinked(t *testing.T) {
	defer func(a, b, c time.Duration) { loginRest, loginLook, loginWait = a, b, c }(loginRest, loginLook, loginWait)
	loginRest, loginLook, loginWait = 300*time.Millisecond, 10*time.Millisecond, time.Millisecond
	s := &Session{path: t.TempDir() + "/client.db"}
	if !s.rested() {
		t.Error("a login that was never used is not due")
	}
	var used []time.Time
	err := s.stayLinked(t.Context(), func(context.Context) error {
		used = append(used, time.Now())
		if len(used) == 4 {
			return ErrUnlinked
		}
		if len(used) > 1 { // the first fails, as without a way to WhatsApp
			return os.WriteFile(s.usedPath(), nil, 0o600)
		}
		return errors.New("no way")
	})
	if !errors.Is(err, ErrUnlinked) || len(used) != 4 {
		t.Fatalf("used %d times: %v", len(used), err)
	}
	if d := used[1].Sub(used[0]); d > 200*time.Millisecond {
		t.Errorf("tried again only after %v", d)
	}
	if d := used[3].Sub(used[2]); d < 250*time.Millisecond {
		t.Errorf("used again after %v", d)
	}
}

// The two directions of a flow end at different moments: run with -race.
func TestUseMeterClosedWhileSending(t *testing.T) {
	var table useTable
	for range 200 {
		m := table.flow(User{App: 1}, "203.0.113.1:443")
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 5 {
				m.up([]byte{0x16, 3, 1, 2, 0})
			}
		}()
		m.close()
		<-done
	}
	if n := table.apps[User{App: 1}].up.Load(); n != 200*5*5 {
		t.Fatalf("counted %d", n)
	}
	if n := table.sites[useSite{User{App: 1}, "203.0.113.1"}].up.Load(); n != 200*5*5 {
		t.Fatalf("counted %d for the site", n)
	}
}

// What an access code may do at the server: only an admin's reaches the machine itself
// and lets others in, and a change counts at once, also for who is connected.
func TestAdminByCode(t *testing.T) {
	const owner = "owner"
	addr, code, path := codeServerFor(t, owner)
	if err := EditServerConfig(path, func(c *ServerConfig) error { c.SetAdmin(owner, true); return nil }); err != nil {
		t.Fatal(err)
	}
	connect := func(code string) *Client {
		t.Helper()
		target, err := parseDNSCode(code)
		if err != nil {
			t.Fatal(err)
		}
		m, _, err := dnsDial(t.Context(), target, nil, addr, ModeHTTPS)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Close() })
		c := NewClient(nil, "")
		c.setMux(m, nil)
		return c
	}
	me := connect(code)
	r, err := me.Manage("add", "maria")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := me.Manage("add", "maria"); err != nil || again.Code != r.Code {
		t.Errorf("asked again: %q, %v", again.Code, err)
	}
	if st, err := connect(r.Code).Dial("tcp", "example.com:80"); err == nil {
		if n, _ := st.Read(make([]byte, 1)); n != 0 {
			t.Error("a code that is only for joining carries traffic")
		}
	}
	joins := NewClient(nil, "")
	_ = joins.SetDNS(r.Code)
	joins.OnState = func(_, detail string) { r.Code = detail }
	if err := joins.joinByCode(t.Context(), connect(r.Code).mux, joins.dns); err != nil {
		t.Fatal(err)
	}
	maria := connect(r.Code)
	if _, err := maria.Manage("add", "joao"); err == nil || !strings.Contains(err.Error(), "only an admin") {
		t.Errorf("an ordinary user let somebody in: %v", err)
	}
	for _, what := range []string{"add", "show", "remove", "admin", "user"} {
		if _, err := me.Manage(what, owner); err == nil {
			t.Errorf("%s: an admin got at an admin from afar", what)
		}
	}
	if all, err := me.Manage("list", ""); err != nil || len(all.People) != 2 || len(all.People[1].Devices) != 1 {
		t.Errorf("the asking client is not listed as connected: %+v, %v", all.People, err)
	}
	list, err := me.Manage("list", ListOnly)
	if err != nil || len(list.People) != 2 || list.People[1].Name != owner || !list.People[1].Admin || !list.People[1].You || list.People[0].Admin || list.People[0].You {
		t.Errorf("list: %+v, %v", list.People, err)
	} else if len(list.People[1].Devices) != 0 {
		t.Error("the connection that only asks is listed as a device")
	} else if d := list.People[0].Devices; len(d) != 1 || d[0].From != "127.0.0.1" || d[0].How != "HTTPS" {
		t.Errorf("maria's devices: %+v", d)
	}

	// Something that listens on this machine, at an address that is not loopback.
	var own string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			own = n.IP.String()
		}
	}
	if own == "" {
		t.Skip("this machine has no address but loopback")
	}
	l, err := net.Listen("tcp", own+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("SSH-2.0"))
			c.Close()
		}
	}()
	reaches := func(c *Client) bool {
		st, err := c.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		b, _ := io.ReadAll(st)
		return string(b) == "SSH-2.0"
	}
	if !reaches(me) || reaches(maria) {
		t.Error("only an admin is to reach the server itself")
	}
	change := func(f func(c *ServerConfig)) {
		c, err := LoadServerConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		f(c)
		if err := c.Save(path); err != nil {
			t.Fatal(err)
		}
	}
	change(func(c *ServerConfig) { c.SetAdmin("maria", true) })
	if !reaches(maria) {
		t.Error("maria was made an admin, and it does not count")
	}
	change(func(c *ServerConfig) { c.SetAdmin("maria", false) })
	if reaches(maria) {
		t.Error("maria is no admin any more, and still gets in")
	}
}
