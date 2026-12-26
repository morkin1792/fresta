package core

import (
	"context"
	"crypto/hmac"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/polymorfa/hypermeow/proto/waE2E"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	"google.golang.org/protobuf/proto"

	"fresta/dnstt/turbotunnel"
)

// ServerConfig is who may use and manage a server. It lives in a file next to
// the session and is changed from the command line or by chat commands.
type ServerConfig struct {
	// Admins lists WhatsApp numbers (digits) that may connect, reach the server itself,
	// and send it commands in a chat with its number. The server's own account always
	// may, by writing in its "message yourself" chat. Access codes have admins of
	// their own, see DNSConfig.
	Admins []string `json:"admins,omitempty"`
	// Allowed lists the other WhatsApp numbers (digits) that may connect. The
	// server's own number always may.
	Allowed []string `json:"allowed,omitempty"`
	// Phones are the WhatsApp numbers (digits) of clients with an access code, and whose
	// each is, by the name on the code. They may connect as that client, see names.go.
	Phones map[string]string `json:"phones,omitempty"`
	// Own is the number (digits) that the server itself is on. Devices on that account
	// always may connect, as the owner. OwnNames are the clients that have been on it
	// and have a code as well; it is only for the list.
	Own      string   `json:"own,omitempty"`
	OwnNames []string `json:"own_names,omitempty"`
	// Added is which admin let a client in: the name on an access code, or a number
	// beginning with +, for both. A client that is not here was let in by the owner.
	Added map[string]string `json:"added,omitempty"`
	// Manager is the only admin number of versions before 0.1.22.
	Manager string `json:"manager,omitempty"`
	// Keys are the devices of all clients, each with its access; Once the codes for the next
	// device to get one; Gone the tokens of the keys that ended last. See keys.go.
	Keys []Key      `json:"keys,omitempty"`
	Once []OnceCode `json:"once,omitempty"`
	Gone []string   `json:"gone,omitempty"`
	// DNS is the setup for access codes, nil if there is none.
	DNS *DNSConfig `json:"dns,omitempty"`
	// Ways are the ways to the server its owner chose to offer; nil, from before
	// there was a choice, is every way that is set up. See Offers.
	Ways []string `json:"ways,omitempty"`
}

// The ways a server can be reached by, the fastest first. An access code serves
// for both HTTPS and DNS.
const (
	WayHTTPS    = "https"    // straight to it, on port 443
	WayWhatsApp = "whatsapp" // calls and messages
	WayDNS      = "dns"      // port 53: DNS queries, and connections straight to it
)

// Offers reports whether the owner wants the server to be reached by way. It
// does not say that WhatsApp is linked.
func (c *ServerConfig) Offers(way string) bool {
	if way != WayWhatsApp && c.DNS == nil {
		return false
	}
	return c.Ways == nil || slices.Contains(c.Ways, way)
}

// LoadServerConfig reads the configuration at path; a missing file is an empty one.
func LoadServerConfig(path string) (*ServerConfig, error) {
	var c ServerConfig
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return &c, err
	}
	if c.Manager != "" {
		c.Admins, c.Manager = append(c.Admins, c.Manager), ""
	}
	return &c, nil
}

// Save writes the configuration to path, readable by its owner only.
func (c *ServerConfig) Save(path string) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(b, '\n'))
}

// EditServerConfig changes the configuration at path as f says. Nobody else can change it
// meanwhile, so f must not wait for anything.
func EditServerConfig(path string, f func(*ServerConfig) error) error {
	defer lockFile(path)()
	c, err := LoadServerConfig(path)
	if err != nil {
		return err
	}
	if err := f(c); err != nil {
		return err
	}
	return c.Save(path)
}

// writeFile replaces path in one step, so a crash mid-write cannot leave half a
// file for the next start to choke on.
func writeFile(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	// On disk before it takes the old file's place: after a power cut the new
	// name could otherwise point at nothing.
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// admin is the running server's access control, usage records and command handling.
type admin struct {
	s *Session
	// upload puts a file on WhatsApp's servers and returns where it is, see callfiles.go.
	upload  func(context.Context, []byte) ([]byte, error)
	uploads fileCount
	path    string // of the configuration file
	start   time.Time

	mu       sync.Mutex
	cfg      *ServerConfig
	cfgFile  os.FileInfo // the file when cfg was read or written
	sessions map[*clientSession]struct{}
	lost     map[string]time.Time // client -> when its last session ended, for a while
	// usage[who][hour] = bytes {to the client, from the client}; hour = unix/3600.
	usage  map[string]map[int64][2]int64
	totals map[string][2]int64 // the same, summed since the server started
	dirty  bool

	saving sync.Mutex // one saveUsage at a time; taken before mu
}

// visitor is who is at the other end of a connection, and how it got here.
type visitor struct {
	who, how string
	tune     func(string) string // by DNS questions only, see dnstune.go
	from     string              // its address, "" if not known
	phone    string              // the number it has on WhatsApp's word, "" if it came in otherwise
	limited  bool                // it came by WhatsApp from another number than the server's own
	key      string              // the access token of its key, "" if it has none
	old      string              // that of the code from before keys which it came in by or has shown, if it has no key
}

// clientSession is one connected client.
type clientSession struct {
	visitor        // who can change, see admin.hello
	plain   string // who it is without its access code
	known   bool   // it came by, or has shown, a key or a code from before keys
	gone    bool   // it has shown a key that has ended
	since   time.Time
	close   func()                     // ends the connection
	files   atomic.Pointer[fileSender] // over a call, to a client that asked for them
}

const usageKeep = 8 * 24 // hours of usage history kept

func newAdmin(s *Session, path string, cfg *ServerConfig) *admin {
	a := &admin{s: s, path: path, cfg: cfg, start: time.Now(), sessions: map[*clientSession]struct{}{}, usage: map[string]map[int64][2]int64{}, totals: map[string][2]int64{}}
	if b, err := os.ReadFile(a.usagePath()); err == nil {
		_ = json.Unmarshal(b, &a.usage)
		for who, hours := range a.usage { // versions before 0.1.30 wrote "dns:" before a name
			if name, ok := strings.CutPrefix(who, "dns:"); ok {
				delete(a.usage, who)
				a.usage[name] = hours
			}
		}
	}
	// cfgFile stays unset, so the file is read again on first use: it may have changed
	// since cfg was read.
	return a
}

// fresh re-reads the configuration if the file changed behind our back (edited
// by hand, or by setup, while the server runs). Call with mu held.
func (a *admin) fresh() {
	fi, err := os.Stat(a.path)
	if err != nil {
		return
	}
	// Each change is a new file. Its time alone does not tell two apart that come
	// within a few thousandths of a second.
	if was := a.cfgFile; was != nil && os.SameFile(fi, was) && fi.ModTime().Equal(was.ModTime()) && fi.Size() == was.Size() {
		return
	}
	if cfg, err := LoadServerConfig(a.path); err == nil {
		a.cfg, a.cfgFile = cfg, fi
		a.settle()
	}
}

func (a *admin) usagePath() string { return strings.TrimSuffix(a.path, ".json") + "-usage.json" }

// run saves usage records once a minute, and cuts off who was removed, until ctx ends.
func (a *admin) run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	look := time.NewTicker(5 * time.Second) // for changes made on the command line
	defer look.Stop()
	for {
		select {
		case <-tick.C:
			a.saveUsage()
		case <-look.C:
			a.mu.Lock()
			a.fresh()
			a.mu.Unlock()
		case <-ctx.Done():
			return
		}
	}
}

// dnsUser returns the client an access token (hex) belongs to; once says that it is only a
// code to join by.
func (a *admin) dnsUser(token string) (name string, once, ok bool) {
	name, _, once, ok = a.dnsUserBy(token, func(t string) string { return t })
	return name, once, ok
}

// dnsUserBy is dnsUser for a client that shows not its token but what made has of it.
func (a *admin) dnsUserBy(shown string, made func(token string) string) (name, token string, once, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	return a.cfg.find(func(t string) bool { return subtle.ConstantTimeCompare([]byte(made(t)), []byte(shown)) == 1 })
}

// dnsMember reports whether a DNS tunnel client's id was made with one of the
// access codes, see dnsClientID.
func (a *admin) dnsMember(id turbotunnel.ClientID) (member, parts bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	_, token, once, member := a.cfg.find(func(t string) bool {
		for _, parts = range []bool{true, false} {
			if hmac.Equal(dnsMark(t, id, parts), id[4:]) {
				return true
			}
		}
		return false
	})
	if once && slices.ContainsFunc(a.cfg.Once, func(o OnceCode) bool { return o.Token == token && time.Now().Unix() >= o.Until }) {
		member = false // nobody's any more
	}
	return member, parts && member
}

func (a *admin) saveUsage() {
	a.saving.Lock()
	defer a.saving.Unlock()
	// Written without mu: all traffic goes through that, and a disk can take its time.
	if b := a.usageToSave(); b != nil {
		_ = writeFile(a.usagePath(), b)
	}
}

// usageToSave returns the records for the file, or nil if it has them already.
func (a *admin) usageToSave() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.dirty {
		return nil
	}
	oldest := time.Now().Unix()/3600 - usageKeep
	for who, hours := range a.usage {
		for h := range hours {
			if h < oldest {
				delete(hours, h)
			}
		}
		if len(hours) == 0 {
			delete(a.usage, who)
		}
	}
	a.dirty = false
	b, _ := json.Marshal(a.usage)
	return b
}

func (a *admin) count(cs *clientSession, toClient, fromClient int) {
	a.mu.Lock()
	who := cs.who
	hours := a.usage[who]
	if hours == nil {
		hours = map[int64][2]int64{}
		a.usage[who] = hours
	}
	h := time.Now().Unix() / 3600
	v := hours[h]
	v[0] += int64(toClient)
	v[1] += int64(fromClient)
	hours[h] = v
	t := a.totals[who]
	t[0] += int64(toClient)
	t[1] += int64(fromClient)
	a.totals[who] = t
	a.dirty = true
	a.mu.Unlock()
}

// enter registers a connected client until the returned function is called.
func (a *admin) enter(v visitor, close func()) (cs *clientSession, leave func()) {
	cs = &clientSession{visitor: v, plain: v.who, since: time.Now(), close: close, known: v.key != ""}
	a.mu.Lock()
	a.fresh()
	if !a.cfg.hasKey(v.key) {
		cs.key, cs.old = "", v.key
	}
	if a.cfg.ended(caller{key: cs.key, old: cs.old}) { // while it logged in
		go close()
	}
	a.sessions[cs] = struct{}{}
	delete(a.lost, v.who)
	a.mu.Unlock()
	if cs.key != "" {
		go a.touch(cs.key)
	}
	return cs, func() {
		a.mu.Lock()
		delete(a.sessions, cs)
		still := false
		for other := range a.sessions {
			still = still || other.who == cs.who
		}
		if !still {
			if a.lost == nil {
				a.lost = map[string]time.Time{}
			}
			a.lost[cs.who] = time.Now()
		}
		a.mu.Unlock()
	}
}

// clientGrace is how long a client that dropped stays listed as possibly
// coming back: its retries are frequent at first, so one that is not back by
// then is taken to be gone.
const clientGrace = 2 * time.Minute

// metered counts a client flow's bytes into the usage records.
type metered struct {
	net.Conn
	a  *admin
	cs *clientSession
}

func (m *metered) Read(p []byte) (int, error) {
	n, err := m.Conn.Read(p)
	m.a.count(m.cs, 0, n)
	return n, err
}

func (m *metered) Write(p []byte) (int, error) {
	n, err := m.Conn.Write(p)
	m.a.count(m.cs, n, 0)
	return n, err
}

func (m *metered) CloseWrite() error {
	closeWrite(m.Conn)
	return nil
}

// senderIDs returns the names a message's sender is known by: WhatsApp gives a
// number, a LID, or both, depending on the chat.
func senderIDs(s *Session, m *events.Message) []string {
	ids := []string{s.phoneOf(m.Info.Sender)}
	for _, j := range []types.JID{m.Info.Sender, m.Info.SenderAlt} {
		if j.User != "" {
			ids = append(ids, j.User)
		}
	}
	return ids
}

// ownAccount reports whether peer is a device of the account this session is
// linked to.
func (s *Session) ownAccount(peer types.JID) bool {
	return peer.User == s.wa.Store.GetLID().User || peer.User == s.Phone()
}

// vouched returns the number of the account behind a JID, or "" if WhatsApp has only told
// its LID yet.
func (s *Session) vouched(peer types.JID) string {
	phone := s.phoneOf(peer)
	switch {
	case s.ownAccount(peer):
		return s.Phone()
	case peer.Server == types.HiddenUserServer && phone == peer.User:
		return ""
	}
	return phone
}

// phoneOf returns the phone number (digits) behind a JID, which may name the
// account by its number or by its LID.
func (s *Session) phoneOf(j types.JID) string {
	if j.Server == types.HiddenUserServer {
		if pn, err := s.wa.Store.LIDs.GetPNForLID(context.Background(), j.ToNonAD()); err == nil && !pn.IsEmpty() {
			return pn.User
		}
	}
	return j.User
}

// is reports whether a sender known by ids is the account behind number, a
// phone number as the owner typed it.
func (a *admin) is(number string, ids ...string) bool {
	if number == "" {
		return false
	}
	if slices.Contains(ids, number) {
		return true
	}
	if a.s == nil {
		return false
	}
	for _, name := range a.s.identities(number) {
		if slices.Contains(ids, name) {
			return true
		}
	}
	return false
}

// Version says which other builds this one works with: client and server check
// each other's and tell the user which side to update when they differ. Raise it
// whenever a change needs both sides updated.
const Version = 8

// onChat handles a chat message that may be a management command: "/status" and
// the like, from the server's own account in its "message yourself" chat, or
// from an admin's number in the chat with the server. Anything that is not
// one of the commands is ordinary chat and is left alone, without an answer.
func (a *admin) onChat(m *events.Message, text string) {
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") || m.Info.IsGroup {
		return
	}
	s := a.s
	self := m.Info.IsFromMe && (m.Info.Chat.User == s.Phone() || m.Info.Chat.User == s.wa.Store.GetLID().User)
	by := caller{rank: rankOwner}
	if !self && !m.Info.IsFromMe {
		by.name, by.rank, _ = a.numberOf(senderIDs(s, m)...)
	}
	if !self && (m.Info.IsFromMe || by.rank < rankAdmin) {
		// Said in the log, so that "the server ignores me" can be told from
		// "the message never arrived".
		s.log.Info().Str("from", s.phoneOf(m.Info.Sender)).Msg("command ignored: not from an admin")
		return
	}
	reply := a.command(fields, by)
	if reply == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Three backticks make WhatsApp show the answer in fixed-width type.
	reply = replyQuote + reply + replyQuote
	if _, err := s.wa.SendMessage(ctx, m.Info.Chat, &waE2E.Message{Conversation: proto.String(reply)}); err != nil {
		s.log.Warn().Err(err).Msg("could not answer a management command")
	}
}

const replyQuote = "```"

const adminHelp = `fresta commands
/clients - who may connect
/add maria - let somebody in with an access code
/add +5511999998888 - let somebody in with their WhatsApp number
/code maria - a code for the next device of maria, for 5 minutes; with 24h at the end, for a day
/number maria +5511999998888 - let maria use WhatsApp too, and up to 3 devices
/remove maria - end that access (or a number's)
/admin maria - make them an admin (or a number); with off at the end, no longer
/status - who is connected, settings
/usage - data used by each
/help - this list
An admin can use these commands and reach the server itself, for SSH.`

// command runs one management command ("/status", "/add", "maria") and
// returns the answer to send back, or "" if it is not a command at all.
func (a *admin) command(args []string, by caller) string {
	word, who := strings.ToLower(args[0]), strings.Join(args[1:], " ")
	what, done := "", ""
	switch word {
	case "/code":
		if who == "" {
			return "fresta: say who: /code maria"
		}
		what = "show"
		if rest, day := strings.CutSuffix(who, " 24h"); day {
			what, who = "day", rest
		}
	case "/number":
		if len(args) < 3 {
			return "fresta: say who, and the number: /number maria +5511999998888"
		}
		what, done = "number", args[1]+" can use WhatsApp too now, and have up to 3 devices."
	case "/add", "/allow": // the second is from before /add did both
		if who == "" {
			return "fresta: say who.\n/add maria - with an access code, which works without WhatsApp\n/add +5511999998888 - with their own WhatsApp number"
		}
		what = "add"
	case "/remove":
		if who == "" {
			return "fresta: say who: /remove maria   or: /remove +5511999998888"
		}
		what, done = "remove", who+" removed and disconnected."
	case "/admin":
		if who != "" {
			what, done = "admin", who+" is now an admin: they can reach the server itself, and add and remove clients. To undo it: /admin "+who+" off"
			if rest, off := strings.CutSuffix(who, " off"); off {
				what, who, done = "user", rest, rest+" is no longer an admin."
			}
		}
	}
	if what != "" {
		r := a.manage(what, who, by)
		if r.Already && what == "add" {
			if who += " (a client already"; r.Code != "" {
				who += ", this is for the next device"
			}
			who += ")"
		}
		switch {
		case r.Error != "":
			return "fresta: " + r.Error
		case r.Already && what == "remove":
			return "fresta: " + who + " is not a client (any more)."
		case r.Code != "":
			valid := "5 minutes"
			if r.Left > int(codeTime.Seconds()) {
				valid = "24 hours"
			}
			return "fresta: internet access for " + who + ". The code works once, on one device, within " + valid + ".\n\n" +
				"1. Install the app: " + appPage + "\n2. Open it, choose \"With an access code\" and paste this message.\n\n" + r.Code + "\n"
		case what == "add", what == "show", what == "day":
			return "fresta: internet access for " + who + ".\n\n1. Install the app: " + appPage +
				"\n2. Open it, choose \"With WhatsApp\" and link it to your WhatsApp.\n3. In its Settings, type the server's number: " + r.Server
		}
		return "fresta: " + done
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fresh()
	switch word {
	case "/help":
		return adminHelp
	case "/status":
		return a.status()
	case "/usage":
		return a.usageReport()
	case "/clients", "/list", "/admin":
		text := "fresta: who may connect. Devices on the server's own WhatsApp account always may."
		for _, p := range a.people(by) {
			text += "\n" + p.Name
			if p.You {
				text += " (you)"
			}
			for _, phone := range p.Phones {
				text += ", +" + phone
			}
			if p.Admin {
				text += " (admin)"
			}
			if p.By != "" {
				text += ", added by " + p.By
			}
		}
		return text + "\n\nTo change it: /add, /code, /number, /remove, /admin and a name or number"
	}
	return ""
}

// appPage is where the app is, for the people who are let in.
const appPage = "https://github.com/morkin1792/fresta/releases/latest"

func (a *admin) save() error {
	err := a.cfg.Save(a.path)
	if err != nil {
		a.cfgFile = nil // the file still says how things are: read it again
		return err
	}
	a.cfgFile, _ = os.Stat(a.path)
	a.settle()
	return nil
}

// status describes the server. Call with mu held.
func (a *admin) status() string {
	var b strings.Builder
	fmt.Fprintf(&b, "fresta server on +%s, up %s (version %d).\n", a.s.Phone(), span(time.Since(a.start)), Version)
	fmt.Fprintf(&b, "Clients: %d.", len(a.people(caller{})))
	if a.cfg.DNS != nil {
		fmt.Fprintf(&b, " Access codes are for %s.", a.cfg.DNS.Host())
	}
	if len(a.sessions) == 0 {
		b.WriteString("\nNobody is connected.")
		return b.String()
	}
	var lines []string
	for cs := range a.sessions {
		lines = append(lines, fmt.Sprintf("%s, %s, for %s", cs.who, cs.how, span(time.Since(cs.since))))
	}
	sort.Strings(lines)
	fmt.Fprintf(&b, "\nConnected now (%d):\n%s", len(lines), strings.Join(lines, "\n"))
	return b.String()
}

// usageReport lists data used per client over the last hours, day and week.
// Call with mu held.
func (a *admin) usageReport() string {
	now := time.Now().Unix() / 3600
	var lines []string
	for who, hours := range a.usage {
		var sum [3][2]int64 // hour, day, week
		for h, v := range hours {
			for i, back := range []int64{2, 24, 7 * 24} { // records are per clock hour
				if now-h < back {
					sum[i][0] += v[0]
					sum[i][1] += v[1]
				}
			}
		}
		lines = append(lines, fmt.Sprintf("%s\n  last 2 hours: %s down, %s up\n  24 hours: %s down, %s up\n  7 days: %s down, %s up", who,
			size(sum[0][0]), size(sum[0][1]), size(sum[1][0]), size(sum[1][1]), size(sum[2][0]), size(sum[2][1])))
	}
	if len(lines) == 0 {
		return "fresta: no data used in the last 7 days."
	}
	sort.Strings(lines)
	return "fresta data used:\n" + strings.Join(lines, "\n")
}

func span(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours())/24)
	case d >= time.Hour:
		return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%d min", int(d.Minutes()))
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", n>>10)
}

// Command sends a management command ("status", "allow +55...") the way the
// owner would type it on the phone: as a chat message, to the session's own
// number or to server if that is another number. It returns the server's answer.
func (s *Session) Command(ctx context.Context, server, command string) (string, error) {
	to := types.NewJID(s.Phone(), types.DefaultUserServer)
	if d := digits(server); d != "" && d != s.Phone() {
		var err error
		if to, err = s.canonical(ctx, d); err != nil {
			return "", err
		}
	}
	word, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(command), "/"), " ")
	if !strings.Contains(adminHelp, "\n/"+strings.ToLower(word)+" ") {
		return adminHelp, nil // not a command: the server would not answer it
	}
	own := to.User == s.Phone()
	answer := make(chan string, 1)
	id := s.wa.AddEventHandler(func(evt any) {
		m, ok := evt.(*events.Message)
		// The answer comes back in the chat the command went to: from our own
		// account when that is the "message yourself" chat, from the server's
		// number otherwise.
		if !ok || m.Info.IsGroup || m.Info.IsFromMe != own {
			return
		}
		text := m.Message.GetConversation()
		if text == "" {
			text = m.Message.GetExtendedTextMessage().GetText()
		}
		if body, ok := strings.CutPrefix(text, replyQuote+"fresta"); ok {
			select {
			case answer <- "fresta" + strings.TrimSuffix(body, replyQuote):
			default:
			}
		}
	})
	defer s.wa.RemoveEventHandler(id)
	msg := &waE2E.Message{Conversation: proto.String("/" + strings.TrimPrefix(strings.TrimSpace(command), "/"))}
	if _, err := s.wa.SendMessage(ctx, to, msg); err != nil {
		return "", err
	}
	select {
	case text := <-answer:
		return text, nil
	case <-time.After(20 * time.Second):
		return "", fmt.Errorf("the server did not answer; is it running and linked to +%s?", to.User)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// ClientInfo describes one client of a running server.
type ClientInfo struct {
	Who       string // its name, as in the list of clients
	How       string // "video call", "files mode", "text mode"; "" if not connected now
	Since     time.Time
	Down, Up  int64 // bytes to and from the client since the server started
	Connected bool
	Lost      time.Time // when it dropped, if it is not connected
	Devices   []Device  // its connections, the oldest first: a client can have several devices
	By        string    // the admin who let it in, "" for the owner
}

// Device is one connection of a client.
type Device struct {
	How   string    `json:"how"`
	From  string    `json:"from,omitempty"` // its address. WhatsApp does not tell, and by the slow DNS way only the network's DNS server shows
	Since time.Time `json:"since"`
	Key   string    `json:"key,omitempty"` // the KeyInfo.ID of the device, "" if it has no key
}

// Clients lists the clients of a running server: those connected, and after
// them those that dropped within the last clientGrace and may be on their way
// back. A client gone for longer is not listed, though what it used keeps
// counting should it return.
func (sv *Server) Clients() []ClientInfo {
	a := sv.adm
	a.mu.Lock()
	defer a.mu.Unlock()
	byWho := map[string]*ClientInfo{}
	for cs := range a.sessions {
		c := byWho[cs.who]
		if c == nil {
			t := a.totals[cs.who]
			c = &ClientInfo{Who: cs.who, Down: t[0], Up: t[1], Connected: true}
			byWho[cs.who] = c
		}
	}
	for _, c := range byWho {
		c.Devices = a.devices(c.Who, nil)
		c.How, c.Since = c.Devices[0].How, c.Devices[0].Since
	}
	for who, when := range a.lost {
		switch {
		case byWho[who] != nil:
		case time.Since(when) > clientGrace:
			delete(a.lost, who)
		default:
			t := a.totals[who]
			byWho[who] = &ClientInfo{Who: who, Down: t[0], Up: t[1], Lost: when}
		}
	}
	out := make([]ClientInfo, 0, len(byWho))
	for _, c := range byWho {
		c.By = a.cfg.Added[c.Who]
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Connected != out[j].Connected {
			return out[i].Connected
		}
		return out[i].Who < out[j].Who
	})
	return out
}

// devices lists the connections of a client, the oldest first. Call with mu held.
func (a *admin) devices(who string, asking *clientSession) (list []Device) {
	for cs := range a.sessions {
		if cs.who == who && cs != asking { // not one that is there only to ask
			d := Device{How: cs.how, From: cs.from, Since: cs.since}
			if cs.key != "" {
				d.Key = keyID(cs.key)
			}
			list = append(list, d)
		}
	}
	slices.SortFunc(list, func(a, b Device) int { return a.Since.Compare(b.Since) })
	return list
}
