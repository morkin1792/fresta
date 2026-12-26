package core

import (
	"context"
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
	move = a.manage("move", "", caller{rank: rankAdmin, name: "+" + a.cfg.Own, old: old["+"+a.cfg.Own]})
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
	if madeKeys.by[c.target+" +"+phone] != "" {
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
	_ = c.SetDNS(foreign)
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

// A device that was just linked to the server's own number gets its key by itself.
func TestJoinByOwnNumber(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "s.db"), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, _ := testServer(t)
	s.wa.Store.ID = &types.JID{User: a.cfg.Own, Device: 3, Server: types.DefaultUserServer}
	c := NewClient(s, "")
	c.TakeCode = true
	var got []string
	c.OnState = func(state, detail string) { got = append(got, state+" "+detail) }
	cm, sm := emuMux(t, 50, 0, 5*time.Millisecond)
	go serveMux(sm, a, visitor{who: "+" + a.cfg.Own, how: howCall, phone: a.cfg.Own}, always(rankOwner))
	c.hello(cm, s, nil, false)
	if len(got) != 1 || !strings.HasPrefix(got[0], "code ") || len(a.cfg.Keys) != 1 {
		t.Errorf("got %v, %d keys", got, len(a.cfg.Keys))
	}
	// The same right after linking, and no longer than it may take if the server is silent.
	c, got = NewClient(s, ""), nil
	c.OnState = func(state, detail string) { got = append(got, state+" "+detail) }
	cm, sm = emuMux(t, 50, 0, 5*time.Millisecond)
	go serveMux(sm, a, visitor{who: "+" + a.cfg.Own, how: "text mode", phone: a.cfg.Own}, always(rankOwner))
	c.fetchOver(t.Context(), cm)
	if len(got) != 1 || !strings.HasPrefix(got[0], "code ") || len(a.cfg.Keys) != 2 {
		t.Errorf("after linking: got %v, %d keys", got, len(a.cfg.Keys))
	}
	c, got = NewClient(s, ""), nil
	c.OnState = func(state, detail string) { got = append(got, state+" "+detail) }
	cm, _ = emuMux(t, 50, 0, 5*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if c.fetchOver(ctx, cm); len(got) != 0 || time.Since(start) > 2*time.Second {
		t.Errorf("a silent server: %v after %v", got, time.Since(start))
	}
}

// Who was cut off does nothing more over the connection that it still has.
func TestCutOff(t *testing.T) {
	a, owner := testServer(t)
	old := newToken()
	if err := a.cfg.AddDNSUser("maria"); err != nil {
		t.Fatal(err)
	}
	a.cfg.DNS.Users["maria"] = old
	code, _ := testClient(a.cfg, "ana")
	a.cfg.SetAdmin("ana", true)
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	connect := func(who, token string) (*clientSession, chan struct{}) {
		closed := make(chan struct{})
		cs, leave := a.enter(visitor{who: who, key: token}, sync.OnceFunc(func() { close(closed) }))
		t.Cleanup(leave)
		return cs, closed
	}
	isClosed := func(closed chan struct{}) {
		t.Helper()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Error("the connection stayed")
		}
	}
	// Somebody has maria's old code, and she gets a new one.
	thief, closed := connect("maria", old)
	mine := newToken()
	if r := a.join(tokenOf(t, a.manage("show", "maria", owner).Code), nil, joinRequest{Token: mine}); r.Error != "" {
		t.Fatalf("%+v", r)
	}
	isClosed(closed)
	if r := a.manage("move", "", a.callerOf(thief, rankGuest)); r.Code != "" || r.Error == "" {
		t.Error("the old code's thief got a new code")
	}
	// An admin's device is cut off, also while it is just logging in.
	key := tokenOf(t, code)
	lost, closed := connect("ana", key)
	a.manage("drop", keyID(key), owner)
	isClosed(closed)
	late, closed := connect("ana", key)
	isClosed(closed)
	for _, cs := range []*clientSession{lost, late} {
		if r := a.manage("add", "evil", a.callerOf(cs, rankAdmin)); !r.Denied || a.cfg.known("evil") {
			t.Errorf("an admin that was cut off: %+v", r)
		}
		if r := a.manage("move", "", a.callerOf(cs, rankAdmin)); r.Code != "" {
			t.Error("and it got a code")
		}
	}
	if !a.cfg.hasKey(mine) {
		t.Error("maria is out")
	}
}

// The answer to a move got lost: the new device can ask again.
func TestMoveAgain(t *testing.T) {
	a, _ := testServer(t)
	code, _ := testClient(a.cfg, "maria")
	old := newToken()
	_ = a.cfg.AddDNSUser("rui")
	a.cfg.DNS.Users["rui"] = old
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	for _, by := range []caller{{name: "maria", key: tokenOf(t, code)}, {name: "rui", old: old}} {
		move, token := tokenOf(t, a.manage("move", "", by).Code), newToken()
		for range 2 {
			if r := a.join(move, nil, joinRequest{Token: token}); r.Code == "" {
				t.Errorf("%s: %+v", by.name, r)
			}
		}
		if _, once, ok := a.dnsUser(move); !ok || !once {
			t.Error("it cannot log in to ask again")
		}
		if r := a.join(move, nil, joinRequest{Token: newToken()}); r.Error != JoinUsed {
			t.Errorf("another device: %+v", r)
		}
	}
	// However often it moves, the used codes do not pile up.
	by := caller{name: "maria"}
	by.key = a.cfg.keysOf("maria")[0].Token
	for range 20 {
		token := newToken()
		a.join(tokenOf(t, a.manage("move", "", by).Code), nil, joinRequest{Token: token})
		by.key = token
	}
	if len(a.cfg.Once) != 2 {
		t.Errorf("%d codes are kept", len(a.cfg.Once))
	}
}

// A client never has more devices than it may, whatever was moved, tied or taken away.
func TestPlaces(t *testing.T) {
	a, owner := testServer(t)
	const phone = "5566777788"
	_, _ = testClient(a.cfg, "maria")
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	a.manage("number", "maria +"+phone, owner)
	joined := func(q joinRequest) string {
		t.Helper()
		cs, leave := a.enter(visitor{who: "maria", phone: phone, limited: true}, func() {})
		defer leave()
		q.Token = newToken()
		if r := a.join("", cs, q); r.Error != "" {
			t.Fatalf("%+v", r)
		}
		return q.Token
	}
	joined(joinRequest{})
	key := joined(joinRequest{})
	// One of three gets a new code all the same: it takes its own place.
	r := a.manage("show", "maria", owner)
	if r := a.join(tokenOf(t, r.Code), nil, joinRequest{Token: newToken()}); r.Error != JoinFull {
		t.Errorf("a fourth: %+v", r)
	}
	again := newToken()
	if r := a.join(tokenOf(t, r.Code), nil, joinRequest{Token: again, Before: keyID(key)}); r.Error != "" || a.cfg.hasKey(key) || a.cfg.Devices("maria") != phonePlaces {
		t.Errorf("one of the three: %+v", r)
	}
	// One that came by the number moves. When that is taken away, it goes too.
	came := a.cfg.keysOf("maria")[1]
	moved := newToken()
	a.join(tokenOf(t, a.manage("move", "", caller{name: "maria", key: came.Token}).Code), nil, joinRequest{Token: moved})
	if came.Phone == "" || !a.cfg.hasKey(moved) {
		t.Fatal("the test is wrong")
	}
	if r := a.manage("remove", "+"+phone, owner); r.Error != "" || a.cfg.hasKey(moved) || a.cfg.Devices("maria") != 1 || !a.cfg.hasKey(again) {
		t.Errorf("without the number: %+v, %d devices", r, a.cfg.Devices("maria"))
	}
	// A number with three devices of its own does not become hers.
	a.manage("add", "+"+phone, owner)
	for range phonePlaces {
		a.cfg.Keys = append(a.cfg.Keys, Key{Client: "+" + phone, Token: newToken(), Phone: phone})
	}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	if r := a.manage("number", "maria +"+phone, owner); r.Error == "" {
		t.Error("a client with four devices")
	}
	cs, leave := a.enter(visitor{who: "+" + phone, phone: phone, limited: true}, func() {})
	defer leave()
	if r := a.hello(cs, "code "+phoneProof(again, phone)); !r.Known || a.cfg.Phones[phone] != "" {
		t.Errorf("tied: %+v %v", r, a.cfg.Phones)
	}
}

// One WhatsApp account typed in two ways stays one client.
func TestNumberTyped(t *testing.T) {
	a, owner := testServer(t)
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "s.db"), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.wa.Store.ID = &types.JID{User: a.cfg.Own, Server: types.DefaultUserServer}
	const typed, other = "5511999998888", "551199998888"
	for _, n := range []string{typed, other} {
		s.names.Store(n, knownNames{ids: []string{n, other, "77777"}})
	}
	for _, n := range []string{a.cfg.Own, "5533900000"} {
		s.names.Store(n, knownNames{ids: []string{n}})
	}
	a.s = s
	_, _ = testClient(a.cfg, "ana")
	_, _ = testClient(a.cfg, "rui")
	a.cfg.SetAdmin("ana", true)
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	if r := a.manage("number", "ana +"+typed, owner); r.Error != "" {
		t.Fatal(r.Error)
	}
	bob := caller{rank: rankAdmin, name: "bob"}
	if a.manage("add", "+"+other, bob).Error == "" || a.manage("number", "rui +"+other, bob).Error == "" {
		t.Error("an admin's number was given away")
	}
	if name, may, _ := a.numberOf("77777"); name != "ana" || may != rankAdmin {
		t.Errorf("the number is %q's", name)
	}
	if r := a.manage("add", "+5533900000", bob); r.Error != "" || r.Already {
		t.Errorf("another number: %+v", r)
	}
}

// A code whose end was not copied is no key.
func TestCodeCutShort(t *testing.T) {
	a, owner := testServer(t)
	code := a.manage("add", "maria", owner).Code
	for n := 1; n < onceMarkLen*8/5; n++ {
		if CheckDNSCode(code[:len(code)-n]) == nil {
			t.Errorf("%d characters short, it passes", n)
		}
	}
	if CheckDNSCode(strings.ToUpper(code)) == nil && !IsOnceCode(strings.ToUpper(code)) {
		t.Error("in capitals it is something else")
	}
}

// What a device asked to join with outlives it, until it has the answer.
func TestJoiningIsKept(t *testing.T) {
	c := NewClient(nil, "")
	c.Joining = t.TempDir() + "/joining"
	first, other := c.madeKey("code"), c.madeKey("another")
	madeKeys.by = map[string]string{} // it is started again
	if c.madeKey("code") != first || c.madeKey("another") != other || first == other {
		t.Error("it asks with another key")
	}
	c.forgetMade("code")
	if madeKeys.by = map[string]string{}; c.madeKey("code") == first {
		t.Error("a key is used twice")
	}
	c.forgetMade("code")
	c.forgetMade("another")
	if len(c.savedKeys()) != 0 {
		t.Error("something is left")
	}
}

// Nothing lets a device in that was removed: it is told so, and does not go on forever. A
// number that is let in goes on trying.
func TestRemovedWithWhatsApp(t *testing.T) {
	deaf := &UnavailableError{Reason: "no answer", NoAnswer: true}
	var ran []Mode
	in := false
	answers := map[Mode]error{modeDirect: ErrDNSDenied, ModeCall: deaf}
	a := auto{code: true, ask: true, join: func(bool) error { return nil }, own: func() bool { return false },
		files: func() bool { return false }, skip: func(error) {},
		letIn: func() bool { return in },
		run:   func(m Mode) error { ran = append(ran, m); return answers[m] }}
	for range 2 {
		if err := a.round(); !errors.Is(err, ErrDNSDenied) {
			t.Errorf("ended with %v", err)
		}
	}
	if !slices.Equal(ran, []Mode{modeDirect, ModeCall, ModeCall}) {
		t.Errorf("tried %v", ran)
	}
	// The network changed while it called: that says nothing.
	answers[ModeCall] = errAgain
	_ = a.round()
	answers[ModeCall] = deaf
	if err := a.round(); !errors.Is(err, ErrDNSDenied) || a.silent != 3 {
		t.Errorf("ended with %v, %d", err, a.silent)
	}
	in = true
	if err := a.round(); errors.Is(err, ErrDNSDenied) {
		t.Error("WhatsApp had let it in, and it gives up")
	}
}

// The server took the code, but its answer got lost and the device was started again.
func TestAnswerLost(t *testing.T) {
	addr, _, path := codeServerFor(t, "ana")
	r, err := Manage(path, "add", "maria")
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(nil, "")
	c.DNSDirect, c.Joining = addr, t.TempDir()+"/joining"
	if err := c.SetDNS(r.Code); err != nil {
		t.Fatal(err)
	}
	token := tokenOf(t, r.Code)
	cfg, err := LoadServerConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if r := newAdmin(nil, path, cfg).join(token, nil, joinRequest{Token: c.madeKey(token)}); r.Code == "" {
		t.Fatalf("%+v", r)
	}
	madeKeys.Lock()
	clear(madeKeys.by)
	madeKeys.Unlock()
	up := make(chan string, 9)
	c.OnState = func(state, detail string) {
		if state == "code" || state == "badcode" {
			up <- state
		}
	}
	go func() { _ = c.Run(t.Context(), ModeHTTPS) }()
	select {
	case state := <-up:
		if state != "code" {
			t.Error("it is shut out")
		}
	case <-time.After(15 * time.Second):
		t.Error("nothing came of it")
	}
}

// By WhatsApp with no place left, a device that would not ask for one is told all the same.
func TestFullIsTold(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "s.db"), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const phone = "5566777788"
	s.wa.Store.ID = &types.JID{User: phone, Device: 3, Server: types.DefaultUserServer}
	a, owner := testServer(t)
	a.manage("add", "+"+phone, owner)
	var keys []string
	for range phonePlaces {
		keys = append(keys, newToken())
		a.cfg.Keys = append(a.cfg.Keys, Key{Client: "+" + phone, Token: keys[len(keys)-1]})
	}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	pending := a.cfg.codeOf(newToken(), true)
	for _, test := range []struct {
		code, before string
		full         bool
	}{
		{"", "", true},
		{pending, "", true},
		{pending, a.cfg.codeOf(keys[0], false), false}, // it has one of the places
		{a.cfg.codeOf(newToken(), false), "", true},    // some code that has ended
	} {
		c := NewClient(s, "+"+a.cfg.Own)
		if c.Before = test.before; test.code != "" {
			_ = c.SetDNS(test.code)
		}
		cm, sm := emuMux(t, 50, 0, 5*time.Millisecond)
		go serveMux(sm, a, visitor{who: "+" + phone, phone: phone, limited: true}, always(rankGuest))
		c.setMux(cm, nil)
		c.hello(cm, s, c.dns, false)
		var no *JoinError
		if full := errors.As(c.refusal(), &no) && no.Why == JoinFull; full != test.full {
			t.Errorf("%+v: %v", test, c.refusal())
		}
		if test.full && test.code == pending { // it takes another's place, and needs the code no more
			c.refused, c.Replace = nil, keyID(keys[1])
			cm, sm := emuMux(t, 50, 0, 5*time.Millisecond)
			go serveMux(sm, a, visitor{who: "+" + phone, phone: phone, limited: true}, always(rankGuest))
			c.setMux(cm, nil)
			c.hello(cm, s, c.dns, false)
			if c.access().once || c.refusal() != nil {
				t.Errorf("it would use the code after all: %v", c.refusal())
			}
		}
		cm.Close()
	}
}

// One device's lost answer outlives what the client's other devices do.
func TestAskAgainLater(t *testing.T) {
	a, owner := testServer(t)
	a.manage("add", "maria", owner)
	a.manage("number", "maria +5566777788", owner)
	first, token := tokenOf(t, a.manage("show", "maria", owner).Code), newToken()
	a.join(first, nil, joinRequest{Token: token})
	a.join(tokenOf(t, a.manage("show", "maria", owner).Code), nil, joinRequest{Token: newToken()})
	if r := a.join(first, nil, joinRequest{Token: token}); r.Code == "" || a.cfg.Devices("maria") != 2 {
		t.Errorf("%+v", r)
	}
}
