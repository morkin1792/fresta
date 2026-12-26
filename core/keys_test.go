package core

import (
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"path/filepath"

	"github.com/polymorfa/hypermeow/types"
	"github.com/rs/zerolog"
)

// testClient makes a client with one device, and returns that one's key.
func testClient(c *ServerConfig, name string) (code string, err error) {
	if err := c.AddDNSUser(name); err != nil {
		return "", err
	}
	c.Keys = append(c.Keys, Key{Client: name, Token: newToken(), Added: time.Now().Unix(), Used: time.Now().Unix()})
	return c.codeOf(c.Keys[len(c.Keys)-1].Token, false), nil
}

func tokenOf(t *testing.T, code string) string {
	t.Helper()
	target, err := parseDNSCode(code)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(target.token)
}

func testServer(t *testing.T) (a *admin, owner caller) {
	t.Helper()
	path := t.TempDir() + "/server.json"
	cfg := &ServerConfig{Own: "5511900000"}
	if err := cfg.SetupDNS("", "203.0.113.7"); err != nil || cfg.Save(path) != nil {
		t.Fatal(err)
	}
	return newAdmin(nil, path, cfg), caller{rank: rankOwner}
}

// A code lets one device in, once and for a short time, and is the same until then.
func TestOnceCode(t *testing.T) {
	a, owner := testServer(t)
	first := a.manage("add", "maria", owner)
	if !IsOnceCode(first.Code) || CheckDNSCode(first.Code) != nil || first.Left < 290 || first.Left > 300 {
		t.Fatalf("added: %+v", first)
	}
	if again := a.manage("show", "maria", owner); again.Code != first.Code {
		t.Error("asked again within the time, the code is another")
	}
	if far := a.manage("day", "maria", owner); far.Code != first.Code || far.Left < 24*3600-10 {
		t.Errorf("for a day: %+v", far)
	}
	if later := a.manage("show", "maria", owner); later.Left < 24*3600-10 {
		t.Error("looking at it made its time shorter")
	}
	once := tokenOf(t, first.Code)
	if _, isOnce, ok := a.dnsUser(once); !ok || !isOnce {
		t.Error("the server does not know its code")
	}

	// Many devices at the same moment.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var in []string
	for range 20 {
		wg.Go(func() {
			token := newToken()
			r := a.join(once, nil, joinRequest{Token: token, Model: "A,|\tphone\n of  maria"})
			mu.Lock()
			defer mu.Unlock()
			if r.Error == "" {
				in = append(in, token)
			} else if r.Error != JoinUsed {
				t.Errorf("refused: %+v", r)
			}
		})
	}
	wg.Wait()
	if len(in) != 1 || a.cfg.Devices("maria") != 1 {
		t.Fatalf("%d devices got in by one code", len(in))
	}
	if r := a.join(once, nil, joinRequest{Token: in[0]}); r.Error != "" || tokenOf(t, r.Code) != in[0] {
		t.Errorf("the device that did not hear the answer: %+v", r)
	}
	if k := a.cfg.Keys[0]; k.Model != "A phone of maria" {
		t.Errorf("model %q", k.Model)
	}

	// The next code is another, and moves the client.
	next := a.manage("show", "maria", owner)
	if next.Code == first.Code || a.manage("show", "maria", owner).Code != next.Code {
		t.Error("a used code came again")
	}
	if name, _, ok := a.dnsUser(in[0]); !ok || name != "maria" {
		t.Error("a code that nobody used yet cut the device off")
	}
	closed := make(chan struct{})
	a.enter(visitor{who: "maria", key: in[0]}, sync.OnceFunc(func() { close(closed) }))
	second := newToken()
	if r := a.join(tokenOf(t, next.Code), nil, joinRequest{Token: second}); r.Error != "" {
		t.Fatalf("%+v", r)
	}
	if _, _, ok := a.dnsUser(in[0]); ok || a.cfg.Devices("maria") != 1 {
		t.Error("the old device still gets in")
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Error("the old device stayed connected")
	}
	if r := a.join(once, nil, joinRequest{Token: in[0]}); r.Error != JoinUsed {
		t.Errorf("the old device came back by its old code: %+v", r)
	}

	// In time, and junk.
	late := tokenOf(t, a.manage("show", "maria", owner).Code)
	for i := range a.cfg.Once {
		a.cfg.Once[i].Until = time.Now().Unix() - 1
	}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	if r := a.join(late, nil, joinRequest{Token: newToken()}); r.Error != JoinExpired {
		t.Errorf("too late: %+v", r)
	}
	if r := a.manage("show", "maria", owner); tokenOf(t, r.Code) == late || r.Left < 290 {
		t.Error("a code that is over came again")
	}
	good := tokenOf(t, a.manage("show", "maria", owner).Code)
	for _, token := range []string{"", "00", strings.Repeat("z", 20), second, good, strings.Repeat("0", 22)} {
		if r := a.join(good, nil, joinRequest{Token: token}); r.Code != "" {
			t.Errorf("joined with the key %q", token)
		}
	}
	if r := a.manage("remove", "maria", owner); r.Error != "" || len(a.cfg.Keys)+len(a.cfg.Once) != 0 {
		t.Errorf("left of maria: %v %v", a.cfg.Keys, a.cfg.Once)
	}
	if _, _, ok := a.dnsUser(good); ok {
		t.Error("the code of a client that is gone works")
	}
}

// A client sees and changes its own devices, and nobody else's.
func TestMine(t *testing.T) {
	a, owner := testServer(t)
	keys := map[string]string{}
	for _, name := range []string{"ana", "maria", "rui"} {
		code, _ := testClient(a.cfg, name)
		keys[name] = tokenOf(t, code)
	}
	a.cfg.SetAdmin("ana", true)
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	maria, ana := caller{name: "maria", key: keys["maria"]}, caller{rank: rankAdmin, name: "ana", key: keys["ana"]}
	r := a.manage("me", "", maria)
	if len(r.People) != 1 || r.People[0].Name != "maria" || len(r.People[0].Keys) != 1 || !r.People[0].Keys[0].You || r.People[0].Places != 1 {
		t.Fatalf("me: %+v", r)
	}
	if r := a.manage("list", "", maria); !r.Denied {
		t.Error("a guest sees everybody")
	}
	if r := a.manage("show", "maria", maria); !r.Denied || r.Code != "" {
		t.Error("a guest makes codes as an admin does")
	}
	if r := a.manage("drop", keyID(keys["rui"]), maria); r.Error == "" || !a.cfg.hasKey(keys["rui"]) {
		t.Error("a guest cut another off")
	}
	if r := a.manage("drop", keyID(keys["ana"]), caller{rank: rankAdmin, name: "rui"}); r.Error == "" {
		t.Error("an admin cut an admin off")
	}
	if r := a.manage("drop", keyID(keys["rui"]), ana); r.Error != "" || a.cfg.hasKey(keys["rui"]) {
		t.Errorf("an admin: %+v", r)
	}
	if r := a.manage("drop", keyID(keys["rui"]), ana); r.Error != "" || !r.Already {
		t.Errorf("dropped twice: %+v", r)
	}
	move := a.manage("move", "", maria)
	if !IsOnceCode(move.Code) || a.manage("move", "", maria).Code != move.Code || a.manage("show", "maria", owner).Code == move.Code {
		t.Errorf("move: %+v", move)
	}
	to := newToken()
	if r := a.join(tokenOf(t, move.Code), nil, joinRequest{Token: to}); r.Error != "" {
		t.Fatalf("%+v", r)
	}
	if a.cfg.hasKey(keys["maria"]) || !a.cfg.hasKey(to) {
		t.Error("it did not move")
	}
	if r := a.manage("move", "", maria); r.Error == "" {
		t.Error("a device without access made a code")
	}
	// A code of a device that is cut off goes with it, and so does one of a client.
	gone := a.manage("move", "", caller{name: "maria", key: to})
	a.manage("drop", keyID(to), ana)
	if r := a.join(tokenOf(t, gone.Code), nil, joinRequest{Token: newToken()}); r.Code != "" {
		t.Error("a lost device got in again by a code that it had made")
	}
	a.manage("remove", "maria", owner)
	if r := a.manage("move", "", caller{name: "maria"}); r.Error == "" || len(a.cfg.Once) != 0 {
		t.Errorf("a client that is gone made a code: %+v %v", r, a.cfg.Once)
	}
	if a.codeRank("ana") != rankAdmin || a.codeRank("maria") != rankGuest {
		t.Error("ranks")
	}
}

// By WhatsApp from a number that was let in, up to three devices get a key each.
func TestPhoneDevices(t *testing.T) {
	a, owner := testServer(t)
	const phone = "5533900000"
	if r := a.manage("add", "+"+phone, owner); r.Error != "" || r.Code != "" {
		t.Fatalf("%+v", r)
	}
	connect := func(who, phone string, limited bool) *clientSession {
		cs, leave := a.enter(visitor{who: who, how: "video call", phone: phone, limited: limited}, func() {})
		t.Cleanup(leave)
		return cs
	}
	var keys []string
	for range phonePlaces {
		cs := connect("+"+phone, phone, true)
		if !a.seated(cs) {
			t.Fatal("no place for a device that is just joining")
		}
		token := newToken()
		if r := a.join("", cs, joinRequest{Token: token}); r.Error != "" || tokenOf(t, r.Code) != token || !a.seated(cs) {
			t.Fatalf("%+v", r)
		}
		if name, _, ok := a.dnsUser(token); !ok || name != "+"+phone {
			t.Errorf("the key is %q's", name)
		}
		if r := a.join("", cs, joinRequest{Token: newToken()}); r.Code != "" {
			t.Error("one device got two keys")
		}
		keys = append(keys, token)
	}
	fourth := connect("+"+phone, phone, true)
	if a.seated(fourth) {
		t.Error("a fourth device has a place")
	}
	token := newToken()
	r := a.join("", fourth, joinRequest{Token: token, Replace: "nobody"})
	if r.Error != JoinFull || len(r.Keys) != phonePlaces || r.Code != "" {
		t.Fatalf("the fourth: %+v", r)
	}
	if r = a.join("", fourth, joinRequest{Token: token, Replace: r.Keys[1].ID}); r.Error != "" || a.cfg.hasKey(keys[1]) || !a.cfg.hasKey(keys[0]) || !a.seated(fourth) {
		t.Errorf("in place of the second: %+v", r)
	}
	// The second comes back, and hears that it is over.
	second := connect("+"+phone, phone, true)
	if r := a.hello(second, "code "+phoneProof(keys[1], phone)); !r.Gone || r.Known || a.seated(second) {
		t.Errorf("a device that was replaced: %+v", r)
	}
	first := connect("+"+phone, phone, true)
	if r := a.hello(first, "code "+phoneProof(keys[0], phone)); !r.Known || !a.seated(first) {
		t.Errorf("a device that is known: %+v", r)
	}

	if r := a.join("", connect("+"+phone, "", true), joinRequest{Token: newToken()}); r.Code != "" {
		t.Error("a key for a device whose number the server does not know, so each time another")
	}

	// By a key alone nobody joins others, or gets another key.
	byKey, leave := a.enter(visitor{who: "+" + phone, how: "HTTPS", key: keys[0]}, func() {})
	defer leave()
	if r := a.join("", byKey, joinRequest{Token: newToken()}); r.Code != "" {
		t.Error("a key made another key")
	}

	// The server's own account has no limit, and is the owner by its keys too.
	for range 5 {
		cs := connect("+"+a.cfg.Own, a.cfg.Own, false)
		if r := a.join("", cs, joinRequest{Token: newToken()}); r.Error != "" {
			t.Fatalf("%+v", r)
		}
	}
	if a.codeRank("+"+a.cfg.Own) != rankAdmin {
		t.Error("the owner's key is no admin's")
	}

	// Without the number there is nothing left of it.
	if r := a.manage("remove", "+"+phone, owner); r.Error != "" || a.cfg.Devices("+"+phone) != 0 {
		t.Errorf("%+v, %d devices", r, a.cfg.Devices("+"+phone))
	}
	if r := a.join("", connect("+"+phone, phone, true), joinRequest{Token: newToken()}); r.Code != "" {
		t.Error("a number that is not let in got a key")
	}
}

// A number is a named client's only if an admin says so. It then has places for more
// devices, which go with the number.
func TestNumberOfName(t *testing.T) {
	a, owner := testServer(t)
	const phone = "5566777788"
	code, _ := testClient(a.cfg, "maria")
	mine := tokenOf(t, code)
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	cs, leave := a.enter(visitor{who: "maria", how: "HTTPS", key: mine}, func() {})
	defer leave()
	if r := a.hello(cs, "phone "+phone); !r.Ask {
		t.Error("she is not told that an admin has to let her number in")
	}
	if _, _, ok := a.numberOf(phone); ok || len(a.cfg.Phones) != 0 {
		t.Fatal("a number got in on a client's word")
	}
	if r := a.manage("number", "maria +"+phone, caller{name: "maria"}); !r.Denied {
		t.Error("she let it in herself")
	}
	for _, bad := range []string{"maria", "maria 123", "+" + phone + " +" + phone, "rui +" + phone, "maria +" + a.cfg.Own} {
		if r := a.manage("number", bad, owner); r.Error == "" {
			t.Errorf("%q was done", bad)
		}
	}
	if r := a.manage("number", "Maria +55 6677 77-88", owner); r.Error != "" {
		t.Fatal(r.Error)
	}
	if name, _, ok := a.numberOf(phone); !ok || name != "maria" || a.cfg.places("maria") != phonePlaces {
		t.Errorf("the number is %q's", name)
	}
	if r := a.hello(cs, "phone "+phone); r.Ask {
		t.Error("asks for what is done")
	}
	other, leave := a.enter(visitor{who: "maria", phone: phone, limited: true}, func() {})
	defer leave()
	token := newToken()
	if r := a.join("", other, joinRequest{Token: token}); r.Error != "" || a.cfg.Devices("maria") != 2 {
		t.Fatalf("%+v", r)
	}
	if r := a.manage("add", "+"+phone, owner); r.Error == "" {
		t.Error("one number for two clients")
	}
	if r := a.manage("remove", "+"+phone, owner); r.Error != "" || a.cfg.hasKey(token) || !a.cfg.hasKey(mine) {
		t.Errorf("without the number: %+v %v", r, a.cfg.Keys)
	}
}

// Codes from before keys go on until a new one is used, or an admin ends them.
func TestOldCode(t *testing.T) {
	a, owner := testServer(t)
	old := map[string]string{}
	for _, name := range []string{"maria", "rui", "+" + a.cfg.Own} {
		old[name] = newToken()
		if a.cfg.DNS.Users == nil {
			a.cfg.DNS.Users = map[string]string{}
		}
		a.cfg.DNS.Users[name] = old[name]
	}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	works := func(name string) bool { _, _, ok := a.dnsUser(old[name]); return ok }
	if i := a.manage("list", "", owner).People[0]; !i.Old || !i.Code {
		t.Errorf("%+v", i)
	}
	r := a.manage("show", "maria", owner)
	if !works("maria") {
		t.Error("it ended before the new one was used")
	}
	if r := a.join(tokenOf(t, r.Code), nil, joinRequest{Token: newToken()}); r.Error != "" || works("maria") || !works("rui") || !works("+"+a.cfg.Own) {
		t.Errorf("%+v", r)
	}
	if r := a.manage("end", "rui", owner); r.Error != "" || works("rui") || !a.cfg.known("rui") {
		t.Errorf("%+v", r)
	}
	// One of the owner's devices moves; the code that others are on stays, unless it was on that.
	own, _ := a.enter(visitor{who: "+" + a.cfg.Own, phone: a.cfg.Own}, func() {})
	key := newToken()
	a.join("", own, joinRequest{Token: key})
	move := a.manage("move", "", a.callerOf(own, rankOwner))
	if r := a.join(tokenOf(t, move.Code), nil, joinRequest{Token: newToken()}); r.Error != "" || a.cfg.hasKey(key) || !works("+"+a.cfg.Own) {
		t.Errorf("%+v", r)
	}
	move = a.manage("move", "", caller{rank: rankAdmin, name: "+" + a.cfg.Own})
	if r := a.join(tokenOf(t, move.Code), nil, joinRequest{Token: newToken()}); r.Error != "" || works("+"+a.cfg.Own) {
		t.Errorf("%+v", r)
	}
}

// The whole way: a client connects with a code, and has a key from then on.
func TestJoinByCode(t *testing.T) {
	addr, _, path := codeServerFor(t, "ana")
	r, err := Manage(path, "add", "maria")
	if err != nil {
		t.Fatal(err)
	}
	type event struct{ state, detail string }
	run := func(code string, before ...string) (*Client, chan event, chan error) {
		c := NewClient(nil, "")
		c.Model, c.DNSDirect, c.Before = "Test phone", addr, strings.Join(before, "")
		if err := c.SetDNS(code); err != nil {
			t.Fatal(err)
		}
		events, ended := make(chan event, 50), make(chan error, 1)
		c.OnState = func(state, detail string) { events <- event{state, detail} }
		go func() { ended <- c.Run(t.Context(), ModeHTTPS) }()
		return c, events, ended
	}
	wait := func(events chan event, state string) string {
		t.Helper()
		for {
			select {
			case e := <-events:
				if e.state == state {
					return e.detail
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("no %q", state)
			}
		}
	}
	first, events, ended := run(r.Code)
	key := wait(events, "code")
	if IsOnceCode(key) || CheckDNSCode(key) != nil {
		t.Fatal("that is no key")
	}
	wait(events, "up")
	me, err := first.Manage("me", "")
	if err != nil || len(me.People) != 1 || len(me.People[0].Keys) != 1 || me.People[0].Keys[0].Model != "Test phone" || !me.People[0].Keys[0].You {
		t.Fatalf("%+v, %v", me, err)
	}
	if d := me.People[0].Devices; len(d) != 1 || d[0].Key != me.People[0].Keys[0].ID {
		t.Errorf("connections: %+v", d)
	}

	_, events2, ended2 := run(r.Code)
	if why := wait(events2, "badcode"); why != JoinUsed {
		t.Errorf("a second device: %q", why)
	}
	var no *JoinError
	if err := <-ended2; !errors.As(err, &no) || !errors.Is(err, ErrDNSDenied) {
		t.Errorf("it ended with %v", err)
	}

	// It moves itself to another device, and is out.
	move, err := first.Manage("move", "")
	if err != nil {
		t.Fatal(err)
	}
	second, events, _ := run(move.Code)
	key = wait(events, "code")
	wait(events, "up")
	// A code that is of no use does not cost a device the key it has.
	_, events, _ = run(move.Code, key)
	wait(events, "badcode")
	if e := <-events; e.state != "up" {
		t.Errorf("then %q, not the key it has, at once", e.state)
	}
	select {
	case err := <-ended:
		if !errors.Is(err, ErrDNSDenied) {
			t.Errorf("the old device ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Error("the old device goes on")
	}
	if me, err := second.Manage("me", ""); err != nil || len(me.People) != 1 || len(me.People[0].Keys) != 1 {
		t.Errorf("%+v, %v", me, err)
	}
}

// The same from WhatsApp, where the client asks by itself.
func TestJoinByPhone(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "s.db"), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const phone = "5566777788"
	s.wa.Store.ID = &types.JID{User: phone, Device: 3, Server: types.DefaultUserServer}
	a, owner := testServer(t)
	a.manage("add", "+"+phone, owner)
	var got []string
	c := NewClient(s, "+"+a.cfg.Own)
	c.OnState = func(state, detail string) { got = append(got, state+" "+detail) }
	hello := func(who visitor, byCode bool) {
		t.Helper()
		got = nil
		cm, sm := emuMux(t, 50, 0, 5*time.Millisecond)
		go serveMux(sm, a, who, always(rankGuest))
		c.setMux(cm, nil)
		c.hello(cm, s, c.dns, byCode)
	}
	by := visitor{who: "+" + phone, phone: phone, limited: true}
	hello(by, false)
	if len(got) != 0 {
		t.Errorf("unasked: %v", got)
	}
	c.TakeCode = true
	hello(by, false)
	if len(got) != 1 || !strings.HasPrefix(got[0], "code ") {
		t.Fatalf("got %v", got)
	}
	key, _ := strings.CutPrefix(got[0], "code ")
	hello(by, false) // when it connects again in the same run
	if len(got) != 0 || len(a.cfg.Keys) != 1 {
		t.Error("it got another key")
	}
	c.own = nil // the next run
	if err := c.SetDNS(key); err != nil {
		t.Fatal(err)
	}
	hello(by, false)
	if len(got) != 0 || len(a.cfg.Keys) != 1 {
		t.Errorf("with a good key: %v", got)
	}
	hello(visitor{who: "+" + phone, key: tokenOf(t, key)}, true)
	if len(got) != 0 {
		t.Errorf("its number is let in, but: %v", got)
	}
	// The key ends: it does not come back by itself.
	a.manage("drop", keyID(tokenOf(t, key)), owner)
	hello(by, false)
	var no *JoinError
	if err := c.refusal(); !errors.As(err, &no) || no.Why != JoinGone || len(a.cfg.Keys) != 0 {
		t.Errorf("refused with %v", err)
	}
	// A key of another server, or a code that an admin ended: it joins.
	if _, left := madeKeys.Load(c.target + " +" + phone); left {
		t.Error("the key would go to the next server too")
	}
	c.refused = nil
	other := &ServerConfig{}
	_ = other.SetupDNS("", "203.0.113.8")
	foreign, _ := testClient(other, "x")
	_ = c.SetDNS(foreign)
	hello(by, false)
	if len(got) != 1 || c.refusal() != nil {
		t.Errorf("got %v, %v", got, c.refusal())
	}
	// All places are taken.
	for len(a.cfg.keysOf("+"+phone)) < phonePlaces {
		a.cfg.Keys = append(a.cfg.Keys, Key{Client: "+" + phone, Token: newToken()})
	}
	c.own = nil
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	hello(by, false)
	if err := c.refusal(); !errors.As(err, &no) || no.Why != JoinFull || len(no.Keys) != phonePlaces {
		t.Fatalf("refused with %v", err)
	}
	c.refused, c.Replace = nil, no.Keys[2].ID
	hello(by, false)
	if len(got) != 1 || c.refusal() != nil || len(a.cfg.keysOf("+"+phone)) != phonePlaces ||
		slices.ContainsFunc(a.cfg.keyInfos("+"+phone, ""), func(k KeyInfo) bool { return k.ID == c.Replace }) {
		t.Errorf("in the place of another: %v, %v", got, c.refusal())
	}
}
