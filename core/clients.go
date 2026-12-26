package core

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
)

// A server's clients: who may connect, and who of them is an admin. A client is either
// a name, which gets in by an access code, or a WhatsApp number; see names.go for who has
// both, and keys.go for their devices. The command line, the app and the commands in a chat
// all come here.

// rank is what a client, or who sends a command, may do.
type rank int

const (
	rankGuest rank = iota // reaches the internet
	rankAdmin             // also the server itself, and lets others in and out
	rankOwner             // also makes and removes admins: a device on the server's own WhatsApp account
)

// caller is who asks for a change: name as in the list of clients, key the access token of
// the device's key ("" without one), and on the connection it asks by, if that is there for
// nothing else.
type caller struct {
	rank
	name string
	key  string
	old  string // the same for a code from before keys
	on   *clientSession
}

func (by caller) token() string {
	if by.key != "" {
		return by.key
	}
	return by.old
}

// ended reports whether what let that caller in does so no more. Until its connection is
// closed it must not get itself in again, or do anything as the client that it was.
func (c *ServerConfig) ended(by caller) bool {
	token := by.token()
	if token == "" {
		return false
	}
	_, _, once, ok := c.find(func(t string) bool { return t == token })
	return !ok || once
}

const noAccess = "this device has no access any more"

// ListOnly goes with "list" from a connection that was only made to ask: it is no device
// to be listed.
const ListOnly = "only"

// ManageReply answers a request about clients, see Client.Manage.
type ManageReply struct {
	Error  string `json:"error,omitempty"`
	Denied bool   `json:"denied,omitempty"` // who asks is not an admin

	Code    string `json:"code,omitempty"`    // of "add", "show" and "day" with a name, and "move": works once,
	Left    int    `json:"left,omitempty"`    // for so many seconds
	Phone   bool   `json:"phone,omitempty"`   // of "drop": the device came in by WhatsApp, and can again
	Server  string `json:"server,omitempty"`  // of the same with a number, of "list", and of "remove" if it was that: the server's own, "" if not known
	Already bool   `json:"already,omitempty"` // of "add" and "remove": it was so before, perhaps by another admin
	By      string `json:"by,omitempty"`      // then, of "add": the admin who let them in, "" for the owner

	// Of "list": the clients, and what kinds the server takes.
	People   []Person `json:"people,omitempty"`
	Codes    bool     `json:"codes,omitempty"`
	WhatsApp bool     `json:"whatsapp,omitempty"`
}

func (r ManageReply) err() error {
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}

// Person is a client of the server.
type Person struct {
	Name  string `json:"name"`           // a WhatsApp number begins with +
	Code  bool   `json:"code,omitempty"` // gets in by HTTPS and DNS: has a key, or a name to get one by a code
	Old   bool   `json:"old,omitempty"`  // has a code from before keys, which works on any number of devices
	Admin bool   `json:"admin,omitempty"`
	You   bool   `json:"you,omitempty"` // it is who asks
	Down  int64  `json:"down"`          // bytes in the last seven days
	Up    int64  `json:"up"`
	By    string `json:"by,omitempty"` // the admin who let them in, "" for the owner

	Phones  []string  `json:"phones,omitempty"`  // the WhatsApp numbers (digits) of who has a name
	Keys    []KeyInfo `json:"keys,omitempty"`    // its devices,
	Places  int       `json:"places,omitempty"`  // how many it may have, 0 for any number,
	Devices []Device  `json:"devices,omitempty"` // and the connections there are now
}

// Number returns the digits of the WhatsApp number that text is, or "" if it is
// something else, such as the name on an access code.
func Number(text string) string {
	d := digits(text) // however it is spaced; two run together are too long
	if len(d) < 8 || len(d) > 15 || strings.ContainsFunc(text, unicode.IsLetter) {
		return ""
	}
	return d
}

// Manage is Client.Manage for the server's owner at the server itself; path is its
// configuration. A running server notices the change.
func Manage(path, what, who string) (ManageReply, error) {
	cfg, err := LoadServerConfig(path)
	if err != nil {
		return ManageReply{}, err
	}
	r := newAdmin(nil, path, cfg).manage(what, who, caller{rank: rankOwner})
	return r, r.err()
}

// codeRank is what the person with that access code may do now.
func (a *admin) codeRank(name string) rank {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	switch {
	case a.cfg.known(name) && a.cfg.IsAdmin(name):
		return rankAdmin
	case strings.HasPrefix(name, "+") && a.cfg.IsAdmin(name): // a key of a number that is one
		return rankAdmin
	}
	return rankGuest
}

// manage lists the clients ("list"), lets one in ("add"), says how their next device gets
// in ("show", or "day" for a code that can be used for a day), removes one ("remove"), makes
// one an admin or no longer one ("admin", "user"), gives a name a WhatsApp number too
// ("number", with both), ends a code from before keys ("end"), or a device ("drop", with its
// id). Only the owner gets at an admin: otherwise a lost phone could shut its owner out.
// What anybody may ask is in mine.
//
// Several admins can be at it at once, each with a list that may be old by now. So
// what is done already is no error, and only "add" makes a client.
func (a *admin) manage(what, who string, by caller) (r ManageReply) {
	fail := func(text string) ManageReply { return ManageReply{Error: text} }
	switch what {
	case "me", "move", "drop":
		return a.mine(what, strings.TrimSpace(who), by)
	}
	if by.rank < rankAdmin {
		return ManageReply{Denied: true, Error: "only an admin can do that. The server's owner makes this client an admin with: sudo fresta server clients admin NAME"}
	}
	who = strings.TrimSpace(who)
	extra := "" // the number for the client who
	if what == "number" {
		var ok bool
		if who, extra, ok = strings.Cut(who, " "); !ok || Number(extra) == "" || Number(who) != "" {
			return fail("give a name and a whole WhatsApp number with its country code, like: maria +5511999998888")
		}
		extra = Number(extra)
	}
	number := Number(who)
	if number != "" && what == "remove" {
		return a.removeNumber(number, by)
	}
	number, extra = a.listedAs(number), a.listedAs(extra)
	if what != "list" {
		defer lockFile(a.path)()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	if a.cfg.ended(by) {
		return ManageReply{Denied: true, Error: noAccess}
	}
	codes, whatsapp := a.cfg.Offers(WayHTTPS) || a.cfg.Offers(WayDNS), a.cfg.Offers(WayWhatsApp)
	if what == "list" {
		r = ManageReply{People: a.people(by), Codes: codes, WhatsApp: whatsapp}
		if a.cfg.Own != "" {
			r.Server = "+" + a.cfg.Own
		}
		return r
	}
	// Maria is maria: a phone's keyboard likes to begin with a capital.
	if number == "" && !a.cfg.known(who) && a.cfg.DNS != nil {
		for name := range a.cfg.DNS.Users {
			if strings.EqualFold(name, who) {
				who = name
			}
		}
	}
	if name := a.cfg.Phones[number]; name != "" {
		return fail(tiedTo(number, name))
	}
	isAdmin := number == "" && a.cfg.IsAdmin(who) || number != "" && a.cfg.IsAdmin("+"+number)
	switch {
	case by.rank != rankOwner && (what == "admin" || what == "user"):
		return fail("only the server's owner can make somebody an admin, or undo it: on the server, or from its own WhatsApp number")
	case by.rank != rankOwner && isAdmin:
		return fail(who + " is an admin. Only the server's owner can do that: on the server, or from its own WhatsApp number")
	case number != "" && !whatsapp && what == "add":
		return fail("this server does not use WhatsApp, so numbers cannot connect. Give them an access code, with a name like: maria")
	case number == "" && !strings.ContainsFunc(who, unicode.IsLetter):
		return fail("give a name in one short word, like maria, or a whole WhatsApp number with its country code, like +5511999998888")
	case number == "" && !codes && what == "add":
		return fail("this server has no access codes: it offers neither HTTPS nor DNS. Add a WhatsApp number instead, like +5511999998888, or turn one on with: sudo fresta server setup")
	}
	key := who
	is := number != "" && (isAdmin || slices.Contains(a.cfg.Allowed, number)) || number == "" && a.cfg.known(who)
	if number != "" {
		key = "+" + number
	}
	if !is && what != "add" {
		if what == "remove" {
			return ManageReply{Already: true}
		}
		return fail(who + " is not a client (any more)")
	}
	if number != "" && number == a.cfg.Own && (what == "admin" || what == "user") {
		return fail(ownAlways(number))
	}
	without := func(list []string) []string {
		return slices.DeleteFunc(list, func(other string) bool { return other == number })
	}
	invite := func() {
		valid := codeTime
		if what == "day" {
			valid = codeTimeFar
		}
		var left time.Duration
		r.Code, left = a.cfg.newCode(who, "", valid)
		r.Left = int(left.Seconds())
	}
	switch what {
	case "add", "show", "day":
		if number != "" && a.s != nil {
			r.Server = "+" + a.s.Phone()
		}
		switch {
		case is:
			r.Already, r.By = true, a.cfg.Added[key]
			if number != "" {
				return r
			}
			if !codes {
				return fail("this server has no access codes: it offers neither HTTPS nor DNS")
			}
			invite()
		case number != "":
			a.cfg.Allowed = append(a.cfg.Allowed, number)
		default:
			if err := a.cfg.AddDNSUser(who); err != nil {
				return fail(err.Error())
			}
			invite()
		}
		if !is && by.rank != rankOwner {
			if a.cfg.Added == nil {
				a.cfg.Added = map[string]string{}
			}
			a.cfg.Added[key] = by.name
		}
	case "remove":
		a.cfg.forget(who)
	case "end":
		if a.cfg.DNS == nil || a.cfg.DNS.Users[key] == "" {
			return ManageReply{Already: true}
		}
		a.cfg.dropMoves(a.cfg.DNS.Users[key])
		if a.cfg.DNS.Users[key] = ""; number != "" {
			delete(a.cfg.DNS.Users, key)
		}
	case "number":
		switch other := a.cfg.Phones[extra]; {
		case !whatsapp:
			return fail("this server does not use WhatsApp, so a number would be of no use")
		case extra == a.cfg.Own:
			return fail(ownAlways(extra))
		case other == who:
			return ManageReply{Already: true}
		case other != "":
			return fail(tiedTo(extra, other))
		case slices.Contains(a.cfg.Admins, extra) && !a.cfg.IsAdmin(who):
			return fail("+" + extra + " is an admin by itself, and " + who + " is not")
		}
		if why := a.cfg.apart(who, []string{extra}); why != "" {
			return fail("+" + extra + " and " + who + " are both clients already, and " + why)
		}
		a.give(who, extra, []string{extra})
	case "admin", "user":
		on := what == "admin"
		switch {
		case number != "":
			a.cfg.Admins, a.cfg.Allowed = without(a.cfg.Admins), without(a.cfg.Allowed)
			if on {
				a.cfg.Admins = append(a.cfg.Admins, number)
			} else {
				a.cfg.Allowed = append(a.cfg.Allowed, number)
			}
		default:
			a.cfg.SetAdmin(who, on)
		}
	default:
		return fail("this server does not know that request; it may need an update")
	}
	if err := a.save(); err != nil {
		return fail("could not save the change: " + err.Error())
	}
	return r
}

// listedAs returns the number as it is on the lists: the same account can be typed in more
// than one way, and must not become two clients. It may have to ask WhatsApp, so call it
// without mu.
func (a *admin) listedAs(number string) string {
	if number == "" || a.s == nil {
		return number
	}
	a.mu.Lock()
	a.fresh()
	listed := slices.Concat([]string{a.cfg.Own}, a.cfg.Admins, a.cfg.Allowed, slices.Sorted(maps.Keys(a.cfg.Phones)))
	a.mu.Unlock()
	if slices.Contains(listed, number) {
		return number
	}
	ids := a.s.identities(number)
	for _, other := range listed {
		if a.is(other, ids...) {
			return other
		}
	}
	return number
}

func tiedTo(number, name string) string {
	return "+" + number + " is the WhatsApp number of " + name + ". Use that name instead, or first take the number away from it: remove +" + number
}

func ownAlways(number string) string {
	return "+" + number + " is the server's own WhatsApp account. Its devices always get in, as the owner. To end that for one of them, unlink it in WhatsApp > Linked devices"
}

// people lists the clients for who asks: first those with an access code. Call with mu
// held.
func (a *admin) people(by caller) (list []Person) {
	week := time.Now().Unix()/3600 - 7*24
	add := func(name string) {
		p := Person{Name: name, Code: a.cfg.known(name), Admin: a.cfg.IsAdmin(name), By: a.cfg.Added[name], Devices: a.devices(name, by.on), You: name == by.name}
		p.Keys, p.Places = a.cfg.keyInfos(name, by.key), a.cfg.places(name)
		if a.cfg.DNS != nil {
			p.Old = a.cfg.DNS.Users[name] != ""
		}
		p.Code = p.Code || p.Old || len(p.Keys) > 0
		for phone, whose := range a.cfg.Phones {
			if whose == name {
				p.Phones = append(p.Phones, phone)
			}
		}
		slices.Sort(p.Phones)
		if slices.Contains(a.cfg.OwnNames, name) {
			p.Phones = append(p.Phones, a.cfg.Own)
		}
		for hour, v := range a.usage[name] {
			if hour > week {
				p.Down, p.Up = p.Down+v[0], p.Up+v[1]
			}
		}
		list = append(list, p)
	}
	var names []string
	if a.cfg.DNS != nil {
		names = slices.DeleteFunc(slices.Sorted(maps.Keys(a.cfg.DNS.Users)), func(name string) bool { return name[0] == '+' }) // those are below
	}
	for _, name := range names {
		add(name)
	}
	if a.cfg.Own != "" && a.cfg.Offers(WayWhatsApp) {
		add("+" + a.cfg.Own)
	}
	for _, number := range a.cfg.Admins {
		if number != a.cfg.Own {
			add("+" + number)
		}
	}
	for _, number := range a.cfg.Allowed {
		if number != a.cfg.Own && !slices.Contains(a.cfg.Admins, number) {
			add("+" + number)
		}
	}
	return list
}

// removeNumber takes a number off the list, or away from the client that has it, and ends
// its connections and what its devices got by it. The number may be typed in another form
// than it was allowed in, and WhatsApp may know it in a third: any of them names the same
// account. WhatsApp may have to be asked about that, so it is done without the lock, which
// all traffic passes through.
func (a *admin) removeNumber(number string, by caller) ManageReply {
	const isAdmin = "that number is an admin. Only the server's owner can remove it: on the server, or from its own WhatsApp number"
	a.mu.Lock()
	a.fresh()
	listed, tied := slices.Concat(a.cfg.Admins, a.cfg.Allowed, []string{a.cfg.Own}), maps.Clone(a.cfg.Phones)
	for _, k := range a.cfg.Keys {
		if k.Phone != "" {
			listed = append(listed, k.Phone)
		}
	}
	a.mu.Unlock()
	ids := []string{number}
	if a.s != nil {
		ids = a.s.identities(number)
	}
	var out []string // it can be on several lists, and in several forms
	for _, other := range slices.Concat(listed, slices.Collect(maps.Keys(tied))) {
		if a.is(other, ids...) {
			out = append(out, other)
		}
	}
	gone := func(other string) bool { return slices.Contains(out, other) }
	defer lockFile(a.path)()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	if a.cfg.ended(by) {
		return ManageReply{Denied: true, Error: noAccess}
	}
	found := slices.ContainsFunc(slices.Concat(a.cfg.Admins, a.cfg.Allowed, []string{a.cfg.Own}), gone)
	for n, name := range a.cfg.Phones {
		if gone(n) {
			if found = true; by.rank != rankOwner && a.cfg.IsAdmin(name) {
				return ManageReply{Error: isAdmin}
			}
		}
	}
	if !found {
		return ManageReply{Already: true}
	}
	if by.rank != rankOwner && slices.ContainsFunc(out, func(other string) bool { return a.cfg.IsAdmin("+" + other) }) {
		return ManageReply{Error: isAdmin}
	}
	var r ManageReply
	if gone(a.cfg.Own) { // what can go are its keys, after a device was lost
		if a.cfg.DNS == nil || a.cfg.DNS.Users["+"+a.cfg.Own] == "" && a.cfg.Devices("+"+a.cfg.Own) == 0 {
			return ManageReply{Error: ownAlways(a.cfg.Own)}
		}
		r.Server = "+" + a.cfg.Own
	}
	var names []string // that had it
	maps.DeleteFunc(a.cfg.Phones, func(n, name string) bool {
		if gone(n) {
			names = append(names, name)
		}
		return gone(n)
	})
	for _, name := range names {
		a.cfg.dropKeys(func(k Key) bool { return k.Client == name && k.Phone != "" && gone(k.Phone) })
		if left := a.cfg.keysOf(name); a.cfg.places(name) == 1 && len(left) > 1 { // the newest stays
			a.cfg.dropKeys(func(k Key) bool { return k.Client == name && k.Token != left[len(left)-1].Token })
		}
	}
	for _, other := range out {
		a.cfg.forget("+" + other)
	}
	a.cfg.Allowed, a.cfg.Admins = slices.DeleteFunc(a.cfg.Allowed, gone), slices.DeleteFunc(a.cfg.Admins, gone)
	for cs := range a.sessions {
		name, isPhone := strings.CutPrefix(cs.who, "+")
		if isPhone && (gone(name) || slices.Contains(ids, name)) || cs.limited && gone(cs.phone) {
			go cs.close() // not under our lock: closing ends in leave()
		}
	}
	if err := a.save(); err != nil {
		return ManageReply{Error: "could not save the change: " + err.Error()}
	}
	return r
}
