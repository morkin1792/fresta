package core

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Each device of a client has a key of its own, so that one can be cut off without the
// others. A key has the form of an access code, but nobody ever types it: the device makes
// it, and tells the server when it joins, see admin.join. That takes one of two things:
//   - a code that works once, for a short time. Who came in by one has one device: the next
//     code that is used moves the client to that device;
//   - to come in by WhatsApp from a number that an admin let in. Such a client has up to
//     phonePlaces devices.
//
// The access codes of versions before 0.1.35 were for all devices of a client, forever.
// They go on until the client gets in by a new one, or an admin ends them.

const (
	codeTime    = 5 * time.Minute // how long a code can be used,
	codeTimeFar = 24 * time.Hour  // and one for somebody far away
	phonePlaces = 3               // devices of a client with a WhatsApp number

	goneKept = 200 // keys remembered after their end, to tell the device
)

// Key is one device's access.
type Key struct {
	Client string `json:"client"`          // as in the list of clients
	Token  string `json:"token"`           // hex
	Model  string `json:"model,omitempty"` // what the device calls itself
	Phone  string `json:"phone,omitempty"` // the WhatsApp number (digits) it came in by, "" if by a code
	Added  int64  `json:"added"`           // unix time
	Used   int64  `json:"used"`            // the last time it connected, to about half a day
}

// OnceCode is a code by which the next device of a client gets its key.
type OnceCode struct {
	Client string `json:"client"`
	Token  string `json:"token"`
	Until  int64  `json:"until"`          // unix time
	From   string `json:"from,omitempty"` // the access token of the device that made it, to move to another
	Used   string `json:"used,omitempty"` // the token that it was exchanged for
}

// KeyInfo is a Key without the secret, for the lists.
type KeyInfo struct {
	ID    string `json:"id"`
	Model string `json:"model,omitempty"`
	Added int64  `json:"added"`
	Used  int64  `json:"used"`
	You   bool   `json:"you,omitempty"` // it is the device that asks
}

// keyID names a key without giving it away.
func keyID(token string) string {
	sum := sha256.Sum256([]byte("fresta key " + token))
	return hex.EncodeToString(sum[:4])
}

func newToken() string {
	token := make([]byte, dnsTokenLen)
	_, _ = rand.Read(token) // never fails
	return hex.EncodeToString(token)
}

// find returns the client whose access token it is for which is says so, and whether that
// is only a code for a new device to join by.
func (c *ServerConfig) find(is func(token string) bool) (name, token string, once, ok bool) {
	if c.DNS == nil {
		return "", "", false, false
	}
	for _, k := range c.Keys {
		if is(k.Token) {
			return k.Client, k.Token, false, true
		}
	}
	for name, token := range c.DNS.Users {
		if token != "" && is(token) {
			return name, token, false, true
		}
	}
	for _, o := range c.Once {
		if is(o.Token) {
			return o.Client, o.Token, true, true
		}
	}
	return "", "", false, false
}

// known reports whether there is a client of that name, as opposed to a number.
func (c *ServerConfig) known(name string) bool {
	if c.DNS == nil || strings.HasPrefix(name, "+") {
		return false
	}
	_, ok := c.DNS.Users[name]
	return ok
}

// exists reports whether there is a client called that, by name or number.
func (c *ServerConfig) exists(name string) bool {
	number, byNumber := strings.CutPrefix(name, "+")
	return c.known(name) || byNumber && number != "" && (number == c.Own || slices.Contains(c.Admins, number) || slices.Contains(c.Allowed, number))
}

func (c *ServerConfig) hasKey(token string) bool {
	return slices.ContainsFunc(c.Keys, func(k Key) bool { return k.Token == token })
}

// keysOf returns the client's devices, the oldest first.
func (c *ServerConfig) keysOf(name string) (list []Key) {
	for _, k := range c.Keys {
		if k.Client == name {
			list = append(list, k)
		}
	}
	return list
}

// Devices returns how many devices the client has a key for.
func (c *ServerConfig) Devices(name string) int { return len(c.keysOf(name)) }

func (c *ServerConfig) keyInfos(name, you string) (list []KeyInfo) {
	for _, k := range c.keysOf(name) {
		list = append(list, KeyInfo{ID: keyID(k.Token), Model: k.Model, Added: k.Added, Used: k.Used, You: k.Token == you})
	}
	return list
}

// places is how many devices the client may have; 0 is any number.
func (c *ServerConfig) places(name string) int {
	number, byNumber := strings.CutPrefix(name, "+")
	if byNumber && number == c.Own {
		return 0
	}
	if byNumber {
		return phonePlaces
	}
	for _, whose := range c.Phones {
		if whose == name {
			return phonePlaces
		}
	}
	return 1
}

// dropKeys ends the keys for which out says so.
func (c *ServerConfig) dropKeys(out func(Key) bool) (n int) {
	c.Keys = slices.DeleteFunc(c.Keys, func(k Key) bool {
		if !out(k) {
			return false
		}
		n++
		c.Gone = append(c.Gone, k.Token)
		c.dropMoves(k.Token)
		return true
	})
	c.Gone = c.Gone[max(0, len(c.Gone)-goneKept):]
	return n
}

// dropMoves ends the codes that a device has made to move by: it has no access any more.
// One that was used stays, for the device that used it to ask again.
func (c *ServerConfig) dropMoves(token string) {
	c.Once = slices.DeleteFunc(c.Once, func(o OnceCode) bool { return o.From == token && o.Used == "" })
}

// NewCode returns the code by which the client's next device joins, and for how long it
// can be used. Until then, and until it is used, it is the same each time. The codes that
// its devices make to move, each with its token as from, are others.
func (c *ServerConfig) NewCode(name string) (code string, left time.Duration) {
	return c.newCode(name, "", codeTime)
}

func (c *ServerConfig) newCode(name, from string, valid time.Duration) (code string, left time.Duration) {
	now := time.Now()
	c.Once = slices.DeleteFunc(c.Once, func(o OnceCode) bool {
		same := o.Client == name && o.From == from && o.Used == ""
		return now.Unix() >= o.Until && (same || now.Unix()-o.Until > 24*3600)
	})
	i := slices.IndexFunc(c.Once, func(o OnceCode) bool { return o.Client == name && o.From == from && o.Used == "" })
	if i < 0 {
		i = len(c.Once)
		c.Once = append(c.Once, OnceCode{Client: name, Token: newToken(), Until: now.Add(valid).Unix(), From: from})
	}
	o := &c.Once[i]
	if valid > codeTime {
		o.Until = max(o.Until, now.Add(valid).Unix())
	}
	return c.codeOf(o.Token, true), time.Unix(o.Until, 0).Sub(now)
}

// ---- joining, at the server ---------------------------------------------------

// joinRequest is what a device sends to join.
type joinRequest struct {
	Token   string `json:"t"`           // the key that it made, hex
	Model   string `json:"m,omitempty"` // what it calls itself
	Replace string `json:"r,omitempty"` // the id of the device whose place it takes, if there is none free
	Before  string `json:"b,omitempty"` // the id of the key that it had until now, which it needs no more
}

// The reasons not to let a device join, in joinReply.Error and JoinError.
const (
	JoinUsed    = "used"    // the code was used, by another device
	JoinExpired = "expired" // it was not used in time
	JoinFull    = "full"    // the client has all the devices it may have
	JoinGone    = "gone"    // not of joining: this device had a key, which has ended
	joinRefused = "refused"
)

type joinReply struct {
	Code  string    `json:"code,omitempty"` // the key as a code, to keep
	Error string    `json:"error,omitempty"`
	Keys  []KeyInfo `json:"keys,omitempty"` // of JoinFull: the devices there are
}

// join lets a device in for good: by the code once, or if that is "" as the client that cs
// is by WhatsApp. Of several that come with one code at the same time, one gets in.
// The same device may ask again, as it may not have heard the answer.
func (a *admin) join(once string, cs *clientSession, q joinRequest) (r joinReply) {
	if raw, err := hex.DecodeString(q.Token); err != nil || len(raw) != dnsTokenLen {
		return joinReply{Error: joinRefused}
	}
	q.Token = strings.ToLower(q.Token)
	defer lockFile(a.path)()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	if !a.cfg.Offers(WayHTTPS) && !a.cfg.Offers(WayDNS) {
		return joinReply{Error: joinRefused}
	}
	whose, _, isCode, there := a.cfg.find(func(t string) bool { return t == q.Token })
	name, phone, o := "", "", OnceCode{}
	at := -1
	if once != "" {
		if at = slices.IndexFunc(a.cfg.Once, func(o OnceCode) bool { return o.Token == once }); at >= 0 {
			o = a.cfg.Once[at]
			name = o.Client
		}
		switch {
		case name != "" && o.Used == q.Token && there && whose == name:
			return joinReply{Code: a.cfg.codeOf(q.Token, false)}
		case name == "" || o.Used != "":
			return joinReply{Error: JoinUsed}
		case time.Now().Unix() >= o.Until:
			return joinReply{Error: JoinExpired}
		}
	} else {
		if slices.Contains(a.cfg.Gone, q.Token) {
			cs.gone = true
			return joinReply{Error: JoinGone}
		}
		if cs.phone == "" || cs.known { // not by WhatsApp, or it cannot be known again, see phoneProof
			return joinReply{Error: joinRefused}
		}
		name, phone = cs.who, cs.phone
		if there && whose == name && !isCode {
			cs.key, cs.known = q.Token, true
			return joinReply{Code: a.cfg.codeOf(q.Token, false)}
		}
	}
	twin := func(k Key) bool { return keyID(k.Token) == keyID(q.Token) }       // the lists could not tell them apart
	if there || !a.cfg.exists(name) || slices.ContainsFunc(a.cfg.Keys, twin) { // or removed just now
		return joinReply{Error: joinRefused}
	}
	places := a.cfg.places(name)
	out := func(k Key) bool {
		return k.Client == name && (once != "" && (places == 1 || k.Token == o.From) || keyID(k.Token) == q.Before)
	}
	left := slices.DeleteFunc(a.cfg.keysOf(name), out)
	if places > 0 && len(left) >= places {
		if !slices.ContainsFunc(left, func(k Key) bool { return keyID(k.Token) == q.Replace }) {
			return joinReply{Error: JoinFull, Keys: a.cfg.keyInfos(name, "")}
		}
		leaves := out
		out = func(k Key) bool { return leaves(k) || k.Client == name && keyID(k.Token) == q.Replace }
	}
	if at >= 0 {
		// Before the keys go, and the codes they made with them: this device may have to
		// ask again.
		a.cfg.Once[at].Used = q.Token
		for _, k := range a.cfg.Keys {
			if k.Token == o.From {
				phone = k.Phone // it goes on in the place of that one, and goes with the number too
			}
		}
	}
	a.cfg.dropKeys(out)
	// The code from before keys was for every device: a new code is in its place. Only that
	// of the server's own number stays, unless it was the moving device's: others of the
	// owner's may have nothing else.
	if old := a.cfg.DNS.Users[name]; old != "" && once != "" && (places > 0 || old == o.From) {
		a.cfg.DNS.Users[name] = ""
		a.cfg.dropMoves(old)
	}
	now := time.Now().Unix()
	a.cfg.Keys = append(a.cfg.Keys, Key{Client: name, Token: q.Token, Model: plainModel(q.Model), Phone: phone, Added: now, Used: now})
	// Used codes are only for the devices that they let in.
	a.cfg.Once = slices.DeleteFunc(a.cfg.Once, func(o OnceCode) bool { return o.Client == name && o.Used != "" && !a.cfg.hasKey(o.Used) })
	if a.save() != nil {
		return joinReply{} // no answer: it tries again, with a code that is still good
	}
	if cs != nil {
		cs.key, cs.known = q.Token, true
	}
	return joinReply{Code: a.cfg.codeOf(q.Token, false)}
}

// plainModel is a device's name as it may be shown: it is the device that says it.
func plainModel(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) || strings.ContainsRune(",|", r) {
			return ' '
		}
		return r
	}, s)
	r := []rune(strings.Join(strings.Fields(s), " "))
	return strings.TrimSpace(string(r[:min(len(r), 40)]))
}

// serveJoin serves a connection that logged in with a code for joining. It is good for
// nothing else.
func (a *admin) serveJoin(m mux, once string) {
	defer time.AfterFunc(2*time.Minute, func() { m.Close() }).Stop()
	for {
		st, err := m.Accept()
		if err != nil {
			return
		}
		_ = st.SetDeadline(time.Now().Add(30 * time.Second))
		if kind, text, err := readHeader(st); err == nil && kind == kindJoin {
			a.answerJoin(st, once, nil, text)
		}
		st.Close()
	}
}

func (a *admin) answerJoin(st net.Conn, once string, cs *clientSession, text string) {
	var q joinRequest
	if json.Unmarshal([]byte(text), &q) != nil {
		return
	}
	_ = json.NewEncoder(st).Encode(a.join(once, cs, q))
	finish(st)
}

// byWhatsApp reports whether the session came by WhatsApp, by whichever account.
func (cs *clientSession) byWhatsApp() bool { return cs.limited || cs.phone != "" }

// seated reports whether the session may use the internet: it has a key, or came by
// WhatsApp from a number that has a place left for a device without one, such as one of an
// older version. Those take a place for as long as they are connected.
func (a *admin) seated(cs *clientSession) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if cs.gone {
		return false
	}
	if !cs.limited || cs.known {
		return true
	}
	n := len(a.cfg.keysOf(cs.who))
	for other := range a.sessions {
		if other.limited && !other.known && other.who == cs.who && other.since.Before(cs.since) {
			n++
		}
	}
	return n < phonePlaces
}

// waitSeat is seated that gives a client that has just connected the time to say who it is.
func (a *admin) waitSeat(cs *clientSession) bool {
	for {
		if a.seated(cs) {
			return true
		}
		if time.Since(cs.since) > 10*time.Second {
			return false
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// touch notes that a key is in use, about twice a day.
func (a *admin) touch(token string) {
	now := time.Now().Unix()
	old := func() *Key {
		i := slices.IndexFunc(a.cfg.Keys, func(k Key) bool { return k.Token == token && now-k.Used > 12*3600 })
		if i < 0 {
			return nil
		}
		return &a.cfg.Keys[i]
	}
	a.mu.Lock()
	due := old() != nil
	a.mu.Unlock()
	if !due {
		return
	}
	defer lockFile(a.path)()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	if k := old(); k != nil {
		k.Used = now
		_ = a.save() // or the next time
	}
}

// ---- what a client may do with its own devices --------------------------------

// mine answers what every client may ask about itself: "me", "move", which gives a code to
// move to another device by, and "drop" with the id of one of its devices.
func (a *admin) mine(what, id string, by caller) (r ManageReply) {
	fail := func(text string) ManageReply { return ManageReply{Error: text} }
	if what != "me" {
		defer lockFile(a.path)()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	codes := a.cfg.Offers(WayHTTPS) || a.cfg.Offers(WayDNS)
	if a.cfg.ended(by) {
		return fail(noAccess)
	}
	if i := slices.IndexFunc(a.cfg.Keys, func(k Key) bool { return k.Token == by.key }); i >= 0 {
		by.name = a.cfg.Keys[i].Client // whose it is now
	}
	switch what {
	case "me":
		r.Codes = codes
		for _, p := range a.people(by) {
			if p.You {
				p.By = ""
				r.People = append(r.People, p)
			}
		}
		return r
	case "move":
		if !codes {
			return fail("this server has no access codes: it offers neither HTTPS nor DNS")
		}
		if !a.cfg.exists(by.name) {
			return fail("only a connected device of a client can do that")
		}
		from := by.token()
		if from == "" { // by WhatsApp, and it has not joined: there is nothing to move
			return fail("this device has no access of its own yet; connect again, then try once more")
		}
		var left time.Duration
		r.Code, left = a.cfg.newCode(by.name, from, codeTime)
		r.Left = int(left.Seconds())
	case "drop":
		i := slices.IndexFunc(a.cfg.Keys, func(k Key) bool { return keyID(k.Token) == id })
		if i < 0 {
			return ManageReply{Already: true}
		}
		k := a.cfg.Keys[i]
		switch {
		case k.Client == by.name && by.name != "", by.rank == rankOwner:
		case by.rank < rankAdmin:
			return fail("that is not a device of yours")
		case a.cfg.IsAdmin(k.Client):
			return fail(k.Client + " is an admin. Only the server's owner can do that: on the server, or from its own WhatsApp number")
		}
		r.Phone = k.Phone != ""
		a.cfg.dropKeys(func(other Key) bool { return other.Token == k.Token })
	}
	if err := a.save(); err != nil {
		return fail("could not save the change: " + err.Error())
	}
	return r
}

// ---- the client ---------------------------------------------------------------

// JoinError says why this device got no key, or lost the one it had.
type JoinError struct {
	Why  string    // JoinUsed and the others
	Keys []KeyInfo // of JoinFull
}

func (e *JoinError) Error() string {
	switch e.Why {
	case JoinUsed:
		return "this access code was already used: each works once. If it was not you who used it, tell the server's admin. Either way, ask for a new one"
	case JoinExpired:
		return "this access code was not used in time; ask for a new one"
	case JoinFull:
		return "this client has all the devices it may have"
	case JoinGone:
		return "this device has no access any more: it was moved to another device, or removed"
	}
	return "the server did not let this device in"
}

// Unwrap makes a bad code the same as one that the server does not know.
func (e *JoinError) Unwrap() error {
	if e.Why == JoinFull || e.Why == JoinGone {
		return nil
	}
	return ErrDNSDenied
}

// madeKeys has the keys that were made to join with, by the code or by server and number, until the
// server has said that it took them: another try has to come with the same. They are in
// Client.Joining too, for a device that is restarted in between.
var madeKeys = struct {
	sync.Mutex
	by map[string]string
}{by: map[string]string{}}

func (c *Client) madeKey(by string) (token string) {
	madeKeys.Lock()
	defer madeKeys.Unlock()
	saved := c.savedKeys()
	if token = madeKeys.by[by]; token == "" {
		token = saved[by]
	}
	if token == "" {
		token = newToken()
	}
	madeKeys.by[by] = token
	if saved[by] != token {
		saved[by] = token
		c.saveKeys(saved)
	}
	return token
}

func (c *Client) forgetMade(by string) {
	madeKeys.Lock()
	defer madeKeys.Unlock()
	delete(madeKeys.by, by)
	if saved := c.savedKeys(); saved[by] != "" {
		delete(saved, by)
		c.saveKeys(saved)
	}
}

func (c *Client) savedKeys() map[string]string {
	saved := map[string]string{}
	if c.Joining != "" {
		if b, err := os.ReadFile(c.Joining); err == nil {
			_ = json.Unmarshal(b, &saved)
		}
	}
	return saved
}

func (c *Client) saveKeys(saved map[string]string) {
	if c.Joining == "" {
		return
	}
	if len(saved) == 0 {
		_ = os.Remove(c.Joining)
		return
	}
	b, _ := json.Marshal(saved)
	if err := writeFile(c.Joining, b); err != nil {
		c.Log.Warn().Err(err).Msg("cannot save the key to join with")
	}
}

// askJoin asks for a key over m. It returns the key as a code, "" if the server gives none.
// When that is kept, forgetMade(by) is due.
func (c *Client) askJoin(ctx context.Context, m mux, by string) (code string, err error) {
	defer context.AfterFunc(ctx, func() { m.Close() })()
	st, err := m.Open()
	if err != nil {
		return "", err
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(40 * time.Second))
	before := ""
	if t, err := parseDNSCode(c.Before); err == nil && !t.once {
		before = keyID(hex.EncodeToString(t.token))
	}
	q, _ := json.Marshal(joinRequest{Token: c.madeKey(by), Model: plainModel(c.Model), Replace: c.Replace, Before: before})
	if err := writeHeader(st, kindJoin, string(q)); err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(st, 16<<10))
	if err != nil {
		return "", err
	}
	var r joinReply
	if len(b) == 0 || json.Unmarshal(b, &r) != nil {
		return "", errors.New("the server's answer was cut off")
	}
	if r.Error == "" && r.Code == "" {
		return "", errors.New("the server could not let this device in now")
	}
	if r.Error != "" && r.Error != JoinFull {
		c.forgetMade(by)
	}
	switch {
	case r.Error == joinRefused:
		return "", nil
	case r.Error != "":
		return "", &JoinError{Why: r.Error, Keys: r.Keys}
	case CheckDNSCode(r.Code) != nil || IsOnceCode(r.Code):
		return "", errors.New("the server's answer makes no sense")
	}
	return r.Code, nil
}

// joinByCode exchanges the code for one device, with which m logged in, for a key.
func (c *Client) joinByCode(ctx context.Context, m mux, t *dnsTarget) error {
	by := hex.EncodeToString(t.token)
	code, err := c.askJoin(ctx, m, by)
	m.Close()
	if err == nil && code == "" {
		err = &JoinError{Why: joinRefused}
	}
	if err != nil {
		return err
	}
	if err := c.SetDNS(code); err != nil {
		return err
	}
	if c.OnState != nil {
		c.OnState("code", code) // not by c.state, which would write it to the log
	}
	c.forgetMade(by)
	return nil
}

// refuse ends the tunnel for good, with why.
func (c *Client) refuse(why error) {
	c.mu.Lock()
	c.refused = why
	c.mu.Unlock()
	c.dropMux()
}

func (c *Client) refusal() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refused
}

func proves(token, phone, shown string) bool {
	return hmac.Equal([]byte(phoneProof(token, phone)), []byte(shown))
}
