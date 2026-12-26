package core

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

// A client has one name, however it comes in: the name that it was added by, or its WhatsApp
// number. A name can have numbers as well, which an admin gives it (ServerConfig.Phones).
// The devices on the server's own account come in as that number, if they have no name.
//
// By WhatsApp the server knows the number, but not which device it is. That it learns from
// the "hello" that a client sends when it is connected:
//   - by WhatsApp, it proves that it has a key, see phoneProof. If it has none, it joins and
//     gets one, see admin.join; with it, it can use the faster ways from the next time on;
//   - by its key, it says which WhatsApp number it has. That is believed for nothing: the
//     server only answers whether an admin still has to let that number in.

// helloReply answers a hello.
type helloReply struct {
	Code  string `json:"code,omitempty"`  // a key to use from now on, for versions that do not make their own
	Known bool   `json:"known,omitempty"` // the key it has shown is good
	Gone  bool   `json:"gone,omitempty"`  // that key has ended
	Ask   bool   `json:"ask,omitempty"`   // an admin has not let its number in
	Full  bool   `json:"full,omitempty"`  // there is no place for it, so it gets no internet as it is
}

// phoneProof shows that who has that WhatsApp number knows the access token (hex). Another
// server that the client calls learns nothing from it, and cannot use it: the number that a
// server checks it with is WhatsApp's word, not the client's.
func phoneProof(token, phone string) string {
	key, _ := hex.DecodeString(token)
	h := hmac.New(sha256.New, key)
	h.Write([]byte("fresta phone " + phone))
	return hex.EncodeToString(h.Sum(nil))
}

// ask sends one question over m and reads the answer into r. A server that does not know
// the question just ends the stream, and leaves r as it is.
func ask(m mux, kind byte, text string, r any) error {
	st, err := m.Open()
	if err != nil {
		return err
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(40 * time.Second))
	if err := writeHeader(st, kind, text); err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(st, 16<<10))
	if err != nil || len(b) == 0 {
		return err
	}
	return json.Unmarshal(b, r)
}

// hello is the client's side, once it is connected over m; t is the access code or key that
// it was started with, nil without one.
func (c *Client) hello(m mux, s *Session, t *dnsTarget, byCode bool) {
	if s == nil || !s.Paired() {
		return
	}
	var r helloReply
	if byCode {
		if ask(m, kindHello, "phone "+s.Phone(), &r) == nil && r.Ask {
			c.state("notice", "ask-number")
		}
		return
	}
	c.mu.Lock()
	if c.own != nil {
		t = c.own
	}
	take := c.TakeCode || c.denied // a code that its server does not take is worth nothing
	c.mu.Unlock()
	// show proves that this device has the key t, and reports whether that settles it.
	show := func(t *dnsTarget) bool {
		proof := ""
		if t != nil {
			proof = phoneProof(hex.EncodeToString(t.token), s.Phone())
		}
		r = helloReply{}
		err := ask(m, kindHello, "code "+proof, &r)
		if err == nil && r.Gone {
			c.refuse(&JoinError{Why: JoinGone})
		}
		return err != nil || r.Known || r.Gone
	}
	if t != nil && t.once { // that one is still to be used, if this device gets by without
		if show(nil) || !r.Full {
			return
		}
		if t, err := parseDNSCode(c.Before); err == nil && !t.once && show(t) {
			return
		}
	} else if (t != nil || !take) && show(t) || !take && !r.Full {
		return
	}
	by := c.target + " +" + s.Phone()
	code, err := c.askJoin(context.Background(), m, by)
	c.Log.Info().Err(err).Bool("key", code != "").Msg("asked the server for a key") // never the key
	var no *JoinError
	switch {
	case errors.As(err, &no):
		c.refuse(no)
	case err == nil && code != "":
		key, _ := parseDNSCode(code)
		c.mu.Lock()
		if c.own = key; c.dns != nil {
			c.dns = key // a code that was still to be used is not needed now
		}
		c.mu.Unlock()
		if c.OnState != nil {
			c.OnState("code", code) // not by c.state, which would write it to the log
		}
		c.forgetMade(by)
	}
}

// fetchTime is how long FetchKey tries.
const fetchTime = 25 * time.Second

// FetchKey gets this device its key as soon as it is linked, so that it has every way to
// connect from the start; the session is connected. It asks as a first connection does, only
// earlier, and the server gives a key for the same reason: WhatsApp says that this device
// is on the server's own account. The key arrives by OnState("code", key). If nothing
// comes, the first connection brings it. A server on another number takes calls only, so
// there it is always the first connection.
func (c *Client) FetchKey(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, fetchTime)
	defer cancel()
	if c.settleNumber(ctx); c.other {
		return
	}
	m, err := c.s.dialMsg(ctx, false)
	if err != nil {
		c.Log.Info().Err(err).Msg("no key yet")
		return
	}
	c.fetchOver(ctx, m)
}

func (c *Client) fetchOver(ctx context.Context, m mux) {
	defer m.Close()
	defer context.AfterFunc(ctx, func() { m.Close() })()
	c.TakeCode = true
	c.hello(m, c.s, nil, false)
}

// hello is the server's side.
func (a *admin) hello(cs *clientSession, text string) (r helloReply) {
	verb, arg, _ := strings.Cut(text, " ")
	if !cs.byWhatsApp() {
		if verb == "phone" {
			number := Number("+" + arg)
			a.onOwn(cs, number, false)
			r.Ask = a.unasked(cs, number)
		}
		return r
	}
	a.mu.Lock()
	a.fresh()
	if arg != "" && cs.phone != "" {
		name, token, once, ok := a.cfg.find(func(t string) bool { return proves(t, cs.phone, arg) })
		switch {
		case ok && !once:
			r.Known, cs.known = true, true
			cs.who = name
			if a.cfg.hasKey(token) {
				cs.key = token
				defer a.touch(token)
			} else {
				cs.old = token
			}
			delete(a.lost, name)
		case slices.ContainsFunc(a.cfg.Gone, func(t string) bool { return proves(t, cs.phone, arg) }):
			r.Gone, cs.gone = true, true
		}
	}
	a.mu.Unlock()
	switch {
	case r.Known:
		a.tie(cs)
		a.onOwn(cs, cs.phone, true)
	case verb == "new" && !r.Gone: // up to 0.1.34
		r.Code = a.olderKey(cs)
	}
	r.Full = !r.Known && !r.Gone && !a.seated(cs)
	return r
}

// olderKey gives a key to a client of up to version 0.1.34. It asks each time it connects,
// until it is started again, and so gets the one that its number has.
func (a *admin) olderKey(cs *clientSession) string {
	const model = "older app"
	a.mu.Lock()
	i := slices.IndexFunc(a.cfg.Keys, func(k Key) bool {
		return k.Client == cs.who && k.Phone == cs.phone && cs.phone != "" && k.Model == model
	})
	if i >= 0 {
		cs.key, cs.known = a.cfg.Keys[i].Token, true
		code := a.cfg.codeOf(cs.key, false)
		a.mu.Unlock()
		return code
	}
	a.mu.Unlock()
	return a.join("", cs, joinRequest{Token: newToken(), Model: model}).Code
}

// unasked reports whether that is a number that would not be let in.
func (a *admin) unasked(cs *clientSession, phone string) bool {
	a.mu.Lock()
	own, offered := a.cfg.Own, a.cfg.Offers(WayWhatsApp)
	a.mu.Unlock()
	if phone == "" || own == "" || phone == own || !offered {
		return false
	}
	_, _, ok := a.numberOf(phone)
	return !ok
}

// tie makes two clients one: a WhatsApp number that was let in by itself, and the name on
// the key that a device on that very number has shown.
func (a *admin) tie(cs *clientSession) {
	phone := cs.phone
	var name string
	var was []string // the same account, as it was let in by its number
	wanted := func() bool {
		a.fresh()
		name = cs.who
		was = []string{phone}
		if plain, ok := strings.CutPrefix(cs.plain, "+"); ok && plain != phone {
			was = append(was, plain)
		}
		// The server's own number is known once it is on WhatsApp.
		if a.cfg.Own == "" || phone == a.cfg.Own || !a.cfg.known(name) || !a.cfg.Offers(WayWhatsApp) || a.cfg.Phones[phone] == name {
			return false
		}
		has := func(list []string) bool {
			return slices.ContainsFunc(was, func(n string) bool { return slices.Contains(list, n) })
		}
		// Together they may have too many devices, or two codes from before keys, of which
		// one would end. Then they stay two.
		if a.cfg.apart(name, was) != "" {
			return false
		}
		// Only what an admin let in; and an admin's number does not lose that to a key
		// which is no admin's.
		return has(a.cfg.Allowed) || has(a.cfg.Admins) && a.cfg.IsAdmin(name)
	}
	a.mu.Lock()
	ok := wanted()
	a.mu.Unlock()
	if !ok {
		return
	}
	defer lockFile(a.path)()
	a.mu.Lock()
	defer a.mu.Unlock()
	if wanted() {
		a.give(name, phone, was)
		_ = a.save() // if that fails, it is tried again when the client is back
	}
}

// apart says why the client called name and the numbers in was cannot be made one, or "".
func (c *ServerConfig) apart(name string, was []string) string {
	devices, codes := c.Devices(name), 0
	for _, who := range append([]string{name}, plus(was)...) {
		if who != name {
			devices += c.Devices(who)
		}
		if c.DNS.Users[who] != "" {
			codes++
		}
	}
	switch {
	case devices > phonePlaces:
		return "together they have more devices than one client may have: first cut some off"
	case codes > 1:
		return "both have an old code, which works on any number of devices: first end one"
	}
	return ""
}

func plus(numbers []string) (names []string) {
	for _, n := range numbers {
		names = append(names, "+"+n)
	}
	return names
}

// give makes phone a number of the client called name, with the devices that it had as a
// client of its own, by the numbers in was. Call with mu held.
func (a *admin) give(name, phone string, was []string) {
	gone := func(n string) bool { return slices.Contains(was, n) }
	a.cfg.Allowed, a.cfg.Admins = slices.DeleteFunc(a.cfg.Allowed, gone), slices.DeleteFunc(a.cfg.Admins, gone)
	for _, n := range was {
		for i := range a.cfg.Keys {
			if a.cfg.Keys[i].Client == "+"+n {
				a.cfg.Keys[i].Client = name
			}
		}
		if old := a.cfg.DNS.Users["+"+n]; old != "" && a.cfg.DNS.Users[name] == "" {
			a.cfg.DNS.Users[name] = old // the code from before keys goes along
		}
		a.cfg.forget("+" + n)
		for other := range a.sessions {
			if other.who == "+"+n {
				other.who, other.plain = name, name
			}
		}
	}
	if a.cfg.Phones == nil {
		a.cfg.Phones = map[string]string{}
	}
	a.cfg.Phones[phone] = name
}

// onOwn keeps for the list that a client with an access code is on the server's own
// WhatsApp account too. If it only says so, it takes an admin to be believed.
func (a *admin) onOwn(cs *clientSession, phone string, proven bool) {
	defer lockFile(a.path)()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	name := cs.who
	if phone == "" || phone != a.cfg.Own || !a.cfg.known(name) || slices.Contains(a.cfg.OwnNames, name) || !proven && !a.cfg.IsAdmin(name) {
		return
	}
	a.cfg.OwnNames = append(a.cfg.OwnNames, name)
	_ = a.save() // or the next time
}

// setOwn notes which number the server is on.
func (a *admin) setOwn(phone string) {
	defer lockFile(a.path)()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	// Versions before 0.1.31 called its devices "me".
	if a.usage["me"] != nil && !a.cfg.known("me") {
		if a.usage["+"+phone] == nil {
			a.usage["+"+phone] = a.usage["me"]
		}
		delete(a.usage, "me")
	}
	if a.cfg.Own == phone {
		return
	}
	if old := a.cfg.Own; old != "" && !slices.Contains(a.cfg.Admins, old) && !slices.Contains(a.cfg.Allowed, old) {
		a.cfg.forget("+" + old)
	}
	a.cfg.Own, a.cfg.OwnNames = phone, nil
	_ = a.save()
}

// dropOwn takes the server's own number off the lists of numbers, where it needs no
// place and would be a second entry. It can be there in another form, which only WhatsApp
// can tell.
func (a *admin) dropOwn(ctx context.Context, s *Session) {
	for !s.online() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	a.mu.Lock()
	listed := slices.Concat(a.cfg.Admins, a.cfg.Allowed)
	a.mu.Unlock()
	a.dropNumbers(slices.DeleteFunc(listed, func(n string) bool { return !a.is(n, s.Phone(), s.wa.Store.GetLID().User) }))
}

func (a *admin) dropNumbers(numbers []string) {
	if len(numbers) == 0 {
		return
	}
	defer lockFile(a.path)()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	gone := func(n string) bool { return slices.Contains(numbers, n) }
	a.cfg.Admins, a.cfg.Allowed = slices.DeleteFunc(a.cfg.Admins, gone), slices.DeleteFunc(a.cfg.Allowed, gone)
	for _, n := range numbers {
		if n != a.cfg.Own {
			a.cfg.forget("+" + n)
		}
	}
	_ = a.save()
}

// forget removes a client's devices and all that is known under its name.
func (c *ServerConfig) forget(name string) {
	if c.DNS != nil {
		c.SetAdmin(name, false) // the next one of that name is somebody else
		delete(c.DNS.Users, name)
	}
	c.Once = slices.DeleteFunc(c.Once, func(o OnceCode) bool { return o.Client == name })
	c.dropKeys(func(k Key) bool { return k.Client == name })
	delete(c.Added, name)
	c.OwnNames = slices.DeleteFunc(c.OwnNames, func(n string) bool { return n == name })
	maps.DeleteFunc(c.Phones, func(_, n string) bool { return n == name })
}

// numberOf returns the client that a WhatsApp account is, known by ids (its number, and its
// LID), and what it may do; ok is false if it may not connect.
func (a *admin) numberOf(ids ...string) (name string, may rank, ok bool) {
	a.mu.Lock()
	a.fresh() // or one who was just taken off would still get in
	admins, allowed := slices.Clone(a.cfg.Admins), slices.Clone(a.cfg.Allowed)
	tied := maps.Clone(a.cfg.Phones)
	maps.DeleteFunc(tied, func(_, n string) bool { return !a.cfg.known(n) })
	nameAdmins := map[string]bool{}
	for _, n := range tied {
		nameAdmins[n] = a.cfg.IsAdmin(n)
	}
	a.mu.Unlock()
	listed := func(list []string) bool {
		i := slices.IndexFunc(list, func(number string) bool { return a.is(number, ids...) })
		if i >= 0 {
			name = "+" + list[i]
		}
		return i >= 0
	}
	switch {
	case listed(admins):
		return name, rankAdmin, true
	case listed(allowed):
		return name, rankGuest, true
	}
	for _, number := range slices.Sorted(maps.Keys(tied)) { // always the same one
		if n := tied[number]; a.is(number, ids...) {
			if nameAdmins[n] {
				return n, rankAdmin, true
			}
			return n, rankGuest, true
		}
	}
	return "", rankGuest, false
}

// settle ends the sessions of devices whose key, or code from before keys, has ended, and gives those whose client is
// gone the name they have without it. Call with mu held, when the configuration has changed.
func (a *admin) settle() {
	for cs := range a.sessions {
		if a.cfg.ended(caller{key: cs.key, old: cs.old}) {
			go cs.close() // not under our lock: closing ends in leave()
		} else if i := slices.IndexFunc(a.cfg.Keys, func(k Key) bool { return k.Token == cs.key }); i >= 0 {
			if whose := a.cfg.Keys[i].Client; whose != cs.who { // the number got a name
				cs.who, cs.plain = whose, whose
			}
		}
		if cs.who != cs.plain && !a.cfg.known(cs.who) {
			cs.who = cs.plain
		}
	}
}

// callerOf is who asks over a session, now.
func (a *admin) callerOf(cs *clientSession, may rank) caller {
	a.mu.Lock()
	defer a.mu.Unlock()
	return caller{rank: may, name: cs.who, key: cs.key, old: cs.old}
}
