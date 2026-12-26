package core

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// A client is one name by its key and by WhatsApp, and nobody becomes another.
func TestOneName(t *testing.T) {
	path := t.TempDir() + "/server.json"
	var keys = map[string]string{}
	if err := EditServerConfig(path, func(c *ServerConfig) error {
		c.Allowed, c.Admins = []string{"5533900000"}, []string{"5544900000"}
		if err := c.SetupDNS("", "203.0.113.7"); err != nil {
			return err
		}
		for _, name := range []string{"maria", "rui", "ana"} {
			code, _ := testClient(c, name)
			keys[name] = tokenOf(t, code)
		}
		c.SetAdmin("ana", true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadServerConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	a := newAdmin(nil, path, cfg)
	a.setOwn("5511900000")
	owner := caller{rank: rankOwner}
	byCode := func(name, says string) *clientSession {
		cs, _ := a.enter(visitor{who: name, how: "HTTPS", key: keys[name]}, func() {})
		if r := a.hello(cs, says); r.Code != "" {
			t.Errorf("%s got a key over its key", name)
		}
		return cs
	}
	byPhone := func(phone, says string) (*clientSession, string) {
		who, _, ok := a.numberOf(phone)
		if phone == a.cfg.Own {
			who, ok = "+"+phone, true
		}
		if !ok {
			t.Fatalf("%s may not connect", phone)
		}
		cs, _ := a.enter(visitor{who: who, how: "video call", phone: phone, limited: phone != a.cfg.Own}, func() {})
		return cs, a.hello(cs, says).Code
	}
	is := func(phone, name string, may rank) {
		t.Helper()
		if got, r, ok := a.numberOf(phone); got != name || r != may || ok != (name != "") {
			t.Errorf("%s is %q (%v, %v), want %q (%v)", phone, got, r, ok, name, may)
		}
	}

	// What a client says of its number lets nobody in, and takes nothing from anybody.
	for _, says := range []string{"5566777788", "5533900000", "5544900000", "5511900000", "junk", ""} {
		byCode("rui", "phone "+says)
		byCode("ana", "phone "+says)
	}
	is("5566777788", "", rankGuest)
	is("5533900000", "+5533900000", rankGuest)
	is("5544900000", "+5544900000", rankAdmin)
	if len(a.cfg.Phones) != 0 {
		t.Errorf("numbers: %v", a.cfg.Phones)
	}

	// By WhatsApp, a key is proven for one number only.
	if cs, code := byPhone("5533900000", "new "+phoneProof(keys["maria"], "5566777788")); cs.who == "maria" || code == "" {
		t.Errorf("another number's proof made it %s, code %q", cs.who, code)
	} else if name, _, ok := a.dnsUser(tokenOf(t, code)); !ok || name != "+5533900000" {
		t.Errorf("the key given to a number is %q's", name)
	}
	a.cfg.Phones = map[string]string{"5533900000": "gone"} // of nobody: does not count
	is("5533900000", "+5533900000", rankGuest)
	delete(a.cfg.Phones, "5533900000")
	if cs, code := byPhone("5533900000", "code"); cs.who != "+5533900000" || code != "" {
		t.Errorf("who did not ask got a code %q", code)
	}
	// It moves to the name on the key it uses, with the devices it had as a number.
	if cs, code := byPhone("5533900000", "code "+phoneProof(keys["maria"], "5533900000")); cs.who != "maria" || code != "" {
		t.Errorf("proven, yet it is %s, code %q", cs.who, code)
	}
	is("5533900000", "maria", rankGuest)
	if len(a.cfg.Allowed) != 0 || a.cfg.Devices("+5533900000") != 0 || a.cfg.Devices("maria") != 2 {
		t.Errorf("still there as a number: %v, %v", a.cfg.Allowed, a.cfg.Keys)
	}
	// An admin's number stays one, but for an admin's name.
	byPhone("5544900000", "code "+phoneProof(keys["maria"], "5544900000"))
	is("5544900000", "+5544900000", rankAdmin)
	byPhone("5544900000", "code "+phoneProof(keys["ana"], "5544900000"))
	is("5544900000", "ana", rankAdmin)

	// The devices on the server's own account are listed under its number, or the name on
	// their key; and the number shows with that name.
	const own = "+5511900000"
	phones := func(name string) []string {
		list := a.manage("list", "", owner).People
		if i := slices.IndexFunc(list, func(p Person) bool { return p.Name == name }); i >= 0 {
			return list[i].Phones
		}
		return []string{"not listed"}
	}
	if r := a.manage("remove", own, owner); r.Error == "" {
		t.Error("the server's own account was removed")
	}
	cs, code := byPhone("5511900000", "new")
	if _, again := byPhone("5511900000", "new"); again != code {
		t.Error("an older app gets another key each time it connects")
	}
	if cs.who != own || code == "" || !a.cfg.IsAdmin(own) || a.cfg.Devices(own) != 1 {
		t.Errorf("the owner's device: %s, code %t", cs.who, code != "")
	}
	if r := a.manage("remove", own, caller{rank: rankAdmin}); r.Error == "" {
		t.Error("an admin ended the owner's keys")
	}
	if r := a.manage("remove", own, owner); r.Error != "" || r.Server != own || a.cfg.Devices(own) != 0 {
		t.Errorf("a lost phone's key: %+v", r)
	}
	if !slices.Equal(phones("maria"), []string{"5533900000"}) || !slices.Equal(phones("ana"), []string{"5544900000", "5511900000"}) {
		t.Errorf("on the server's own number: %v, %v", phones("maria"), phones("ana"))
	}
	mine, _ := byPhone("5511900000", "code "+phoneProof(keys["rui"], "5511900000"))
	if mine.who != "rui" || a.cfg.Phones["5511900000"] != "" || !slices.Contains(phones("rui"), "5511900000") {
		t.Errorf("the owner's device with a key: %s, %v", mine.who, phones("rui"))
	}
	if r := a.manage("show", "MARIA", owner); r.Error != "" || !slices.ContainsFunc(a.cfg.Once, func(o OnceCode) bool { return o.Client == "maria" }) {
		t.Error("MARIA is not maria")
	}
	// Its number on a list as well, in another form, is no second entry.
	a.cfg.Admins = append(a.cfg.Admins, "5511900000", "55119900000")
	a.dropNumbers([]string{"5511900000", "55119900000"})
	if slices.Contains(a.cfg.Admins, "5511900000") || slices.Contains(a.cfg.Admins, "55119900000") {
		t.Errorf("admins: %v", a.cfg.Admins)
	}

	// One entry each, and removing it closes both ways, also from the server's terminal.
	if list := a.manage("list", "", owner).People; len(list) != 4 {
		t.Errorf("%d clients: %+v", len(list), list)
	}
	if r := a.manage("admin", "+5533900000", owner); r.Error == "" {
		t.Error("went past the name of that number")
	}
	for _, name := range []string{"maria", "rui"} {
		if _, err := Manage(path, "remove", name); err != nil {
			t.Fatal(err)
		}
	}
	is("5533900000", "", rankGuest)
	if len(a.cfg.Phones) != 1 || mine.who != own || len(a.cfg.OwnNames) != 1 {
		t.Errorf("left over: %v, %s", a.cfg.Phones, mine.who)
	}
}

// A start that nobody looks at goes on trying where one by the user says that it failed.
func TestPatient(t *testing.T) {
	cfg := &ServerConfig{}
	_ = cfg.SetupDNS("", "127.0.0.1")
	code, _ := testClient(cfg, "maria")
	for _, patient := range []bool{false, true} {
		t.Run(fmt.Sprint(patient), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			again := make(chan struct{}, 100)
			c := NewClient(nil, "")
			c.Patient, c.DNSDirect = patient, "127.0.0.1:1" // nothing is there
			c.SetResolvers([]string{"127.0.0.1:1"})
			c.OnState = func(state, _ string) {
				if state == "reconnecting" {
					again <- struct{}{}
				}
			}
			if err := c.SetDNS(code); err != nil {
				t.Fatal(err)
			}
			ended := make(chan error, 1)
			go func() { ended <- c.RunAuto(ctx, false) }()
			select {
			case <-again:
				if !patient {
					t.Error("it goes on by itself")
				}
			case err := <-ended:
				if patient || ctx.Err() != nil {
					t.Errorf("it ended: %v", err)
				}
			}
			cancel()
		})
	}
}
