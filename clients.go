package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"fresta/core"
)

// The clients of a server, those with an access code and those with a WhatsApp number
// alike: at the server itself, and from an admin's computer.

// clientBook is where the clients are kept: do asks for a change, as core.Manage does.
type clientBook struct {
	do    func(what, who string) (core.ManageReply, error)
	cmd   string // how the user calls this command
	owner bool   // may make admins, and see their codes
}

var changes = []string{"add", "code", "number", "remove", "admin", "end", "move", "drop"}

// clientsCommand is "server clients", and "client manage", which does the same from afar.
// Said without the side, "clients" is for the server if there is one here.
func clientsCommand(ctx context.Context, args []string) error {
	remote := command == "manage"
	if !remote {
		if done, err := viaService(ctx, append([]string{"clients"}, args...)...); done {
			return err
		}
		if _, err := os.Stat(configPath()); err != nil {
			if side == "server" {
				return fmt.Errorf("there is no server here yet. Set it up with: %s setup", wp())
			}
			remote = true
		}
	}
	book := clientBook{cmd: wp() + " clients", owner: true, do: func(what, who string) (core.ManageReply, error) {
		r, err := core.Manage(configPath(), what, who)
		if what == "list" && *dir == svcState { // who is connected, the running service knows
			online, _ := readDevices()
			for i, p := range r.People {
				for _, c := range online {
					if c.Who == p.Name {
						r.People[i].Devices = c.Devices
					}
				}
			}
		}
		return r, err
	}}
	if remote {
		book.cmd = "./fresta client manage"
		if err := asUser(); err != nil {
			return err
		}
		given := *accessCode != ""
		if err := rememberCode(); err != nil {
			return err
		}
		linked := core.Linked(filepath.Join(*dir, "client.db"))
		running := net.Conn(nil)
		if !given && (len(args) == 0 || slices.Contains(changes, args[0])) {
			running, _ = net.Dial("unix", clientSocket())
		}
		switch {
		case running != nil: // the client that is connected has the way to the server
			running.Close()
			book.do, book.owner = askRunning, false
		case *accessCode != "" && !(linked && len(args) > 0 && !slices.Contains(changes, args[0])):
			do, hangUp, err := askByCode(ctx)
			var no *core.JoinError
			if errors.As(err, &no) && no.Why == core.JoinFull {
				return noPlace(no)
			}
			if err != nil {
				return err
			}
			defer hangUp()
			book.do, book.owner = func(what, who string) (core.ManageReply, error) {
				if what == "list" {
					who = core.ListOnly
				}
				r, err := do(what, who)
				noteAdmin(what, r, err)
				return r, err
			}, false
		case linked && len(args) > 0 && slices.Contains([]string{"move", "drop", "end"}, args[0]): // not in the chat
			return errors.New("connect first: sudo ./fresta client connect. Then run this again in another terminal")
		case linked:
			if len(args) == 0 {
				args = []string{"clients"}
			}
			return chat(ctx, args) // the same commands, in the chat with the server
		default:
			return errors.New("this computer does not get to a server yet. See to that with: ./fresta client login")
		}
	}
	if len(args) == 0 {
		if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
			return book.menu(ctx)
		}
		r, err := book.do("list", "")
		if r.Denied {
			r, err = book.do("me", "")
		}
		if err == nil {
			fmt.Println(strings.Join(clientLines(r), "\n"))
		}
		return err
	}
	what, last := args[0], ""
	if len(args) == 3 {
		last = args[2]
	}
	off, day := what == "admin" && last == "off", (what == "add" || what == "code") && last == "24h"
	if !slices.Contains(changes, what) || len(args) > 3 || last != "" && !off && !day && what != "number" || what == "number" && last == "" {
		return fmt.Errorf("the commands are: %[1]s, and with one of these behind it: add NAME, code NAME, number NAME +NUMBER, remove NAME, admin NAME, end NAME%s. In place of a name it can be a WhatsApp number, like +5511999998888 without spaces. For what they do: ./fresta help clients", book.cmd, map[bool]string{true: ", move"}[remote])
	}
	if what == "move" {
		return book.change("move", "")
	}
	if len(args) == 1 {
		switch {
		case !isTerminal(os.Stdin):
			return fmt.Errorf("say who: %s %s maria     or a WhatsApp number: %[1]s %[2]s +5511999998888", book.cmd, what)
		case what == "add":
			r, err := book.do("list", "")
			if err != nil {
				return err
			}
			_, err = book.add(ctx, r)
			return err
		}
		return book.menu(ctx)
	}
	who := args[1]
	switch {
	case off:
		what = "user"
	case what == "code":
		what = "show"
	case what == "number":
		who += " " + last
	}
	if !day {
		return book.change(what, who)
	}
	if what == "add" {
		added, err := book.do("add", who)
		if err != nil {
			return err
		}
		r, err := book.do("day", who)
		if err == nil {
			r.Already, r.By = added.Already, added.By
			book.tell("add", who, r)
		}
		return err
	}
	return book.change("day", who)
}

// change does one thing and says what came of it.
func (b clientBook) change(what, who string) error {
	r, err := b.do(what, who)
	if err == nil {
		b.tell(what, who, r)
	}
	return err
}

func (b clientBook) tell(what, who string, r core.ManageReply) {
	if r.Already && what == "add" {
		by := ""
		if r.By != "" {
			by = ", added by " + r.By
		}
		fmt.Printf("%s was a client already%s. If this is for somebody else, choose another name.\n\n", who, by)
	}
	switch {
	case r.Already && what == "remove":
		fmt.Printf("%s is not a client (any more).\n", who)
	case what == "end" && r.Already:
		fmt.Printf("%s has no old code (any more).\n", who)
	case what == "end":
		fmt.Printf("✅ The old code of %s has ended. Devices that used it need a new code, or come back by WhatsApp.\n", who)
	case what == "number":
		fmt.Printf("✅ %s can use WhatsApp too, and have up to 3 devices. To undo it: %s remove %s\n", strings.Fields(who)[0], b.cmd, "+"+core.Number(who[strings.Index(who, " ")+1:]))
	case what == "drop" && r.Already:
		fmt.Println("That device had no access any more.")
	case what == "drop" && r.Phone:
		fmt.Println("✅ That device is cut off within seconds. It came in by WhatsApp: if it is lost, or not yours,\n   also remove it in WhatsApp > Linked devices, or it can get in again.")
	case what == "drop":
		fmt.Println("✅ That device is cut off within seconds.")
	case what == "move":
		fmt.Printf("✅ To move your access to another device, use this code there:\n\n    %s\n\n%s\nWhen it is used, this device loses its access. Until then nothing changes.\n", r.Code, codeHelp(r.Code, time.Duration(r.Left)*time.Second))
		showQR(r.Code)
	case what == "remove" && r.Server != "":
		fmt.Printf("✅ The devices of %s have lost their keys. Those still linked to that WhatsApp get a new one by themselves.\n", who)
	case what == "remove" && core.Number(who) != "":
		fmt.Printf("✅ %s removed, with the devices that came in by it. They are cut off within seconds.\n", who)
	case what == "remove":
		fmt.Printf("✅ %s removed. They are cut off within seconds, on all their devices.\n", who)
	case what == "admin":
		fmt.Printf("✅ %s is now an admin: they can reach the server itself (for SSH), and add and remove clients.\n", who)
	case what == "user":
		fmt.Printf("✅ %s is no longer an admin.\n", who)
	case r.Code != "":
		fmt.Printf("✅ Access code for %s. Give it to them and nobody else:\n\n    %s\n\n%s", who, r.Code, codeHelp(r.Code, time.Duration(r.Left)*time.Second))
		showQR(r.Code)
		if r.Left < 3600 {
			fmt.Printf("\nAre they far away? For a code that can be used for 24 hours: %s code %s 24h\n", b.cmd, who)
		}
		if r.Already {
			fmt.Printf("\nIf %s has a device already, that one loses its access when the code is used.\n(With a WhatsApp number there is room for 3.)\n", who)
		}
	default:
		server := r.Server
		if server == "" { // at the server itself
			server = "+" + core.LinkedNumber(filepath.Join(*dir, "server.db"))
		}
		if server == "+" {
			server = "THE-SERVER'S-NUMBER"
			defer fmt.Printf("\nThe server is not linked to WhatsApp (any more), which this needs. To link it: %s setup\n", wp())
		}
		fmt.Printf(`✅ %s may connect with their own WhatsApp. On their device:

    Android:  the app > "With WhatsApp", and link it to their WhatsApp. Then
              Settings > Server's WhatsApp number: %s
    Linux:    ./fresta client login, choose WhatsApp, then:
              sudo ./fresta client connect -server %[2]s
`, who, server)
	}
}

// clientLines describes the clients, each with its devices on lines below.
func clientLines(r core.ManageReply) []string {
	var lines []string
	for _, p := range r.People {
		icon, admin := "🔑", ""
		switch number := strings.HasPrefix(p.Name, "+"); {
		case number && p.Code, len(p.Phones) > 0:
			icon = "🔑💬"
		case number, !p.Code: // the owner, without a code
			icon = "💬"
		}
		if p.You {
			admin = " (you)"
		}
		if p.Admin {
			admin += " ⭐ admin"
		}
		if p.By != "" {
			admin += ", added by " + p.By
		}
		line := fmt.Sprintf("%s %s%s   (last 7 days: %s down, %s up)", icon, p.Name, admin, amount(p.Down), amount(p.Up))
		if p.Name == r.Server {
			line += "\n        the server's own WhatsApp: devices linked to it always get in"
		}
		for _, phone := range p.Phones {
			if line += "\n        💬 +" + phone; "+"+phone == r.Server {
				line += ", the server's own WhatsApp"
			}
		}
		if p.Old {
			line += "\n        ⚠️  has an old code, which works on any number of devices"
		}
		for _, k := range p.Keys {
			line += "\n        📱 " + keyText(k)
			for _, d := range p.Devices {
				if d.Key == k.ID {
					line += "\n           connected " + deviceText(d)
				}
			}
		}
		for _, d := range p.Devices {
			if d.Key == "" {
				line += "\n        📱 connected " + deviceText(d)
			}
		}
		lines = append(lines, line)
	}
	return lines
}

// keyText describes a device that has access.
func keyText(k core.KeyInfo) string {
	name := k.Model
	if name == "" {
		name = "a device"
	}
	if k.You {
		name += " (this one)"
	}
	return fmt.Sprintf("%s, since %s, last used %s", name, time.Unix(k.Added, 0).Format("2 Jan 2006"), time.Unix(k.Used, 0).Format("2 Jan"))
}

// mine is the menu of who is no admin: their own devices.
func (b clientBook) mine(ctx context.Context) error {
	r, err := b.do("me", "")
	if err != nil {
		return err
	}
	fmt.Print("\n👤 Your access\n\n   ", strings.Join(clientLines(r), "\n   "), "\n\n")
	list, ids := []string{"📱 Move to another device: get a code for it"}, []string{""}
	for _, p := range r.People {
		for _, k := range p.Keys {
			if !k.You {
				list, ids = append(list, "🚫 Cut off "+keyText(k)), append(ids, k.ID)
			}
		}
	}
	n, err := pick(ctx, list)
	if err != nil || n < 0 {
		return err
	}
	fmt.Println()
	if n == 0 {
		return b.change("move", "")
	}
	return b.change("drop", ids[n])
}

// menu shows the clients and changes them, until the user leaves.
func (b clientBook) menu(ctx context.Context) error {
	for {
		r, err := b.do("list", "")
		if r.Denied {
			return b.mine(ctx)
		}
		if err != nil {
			return err
		}
		fmt.Print("\n👥 Clients: who may connect\n   🔑 has an access code   💬 has WhatsApp\n\n")
		list := append(clientLines(r), "➕ Add a client")
		n, err := pick(ctx, list)
		if err != nil || n < 0 {
			return err
		}
		acted := false
		if n == len(r.People) {
			acted, err = b.add(ctx, r)
		} else {
			acted, err = b.edit(ctx, r.People[n], r)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			fmt.Println("❌", err)
		}
		if err != nil || acted { // before the list pushes it off the screen
			if _, err := ask(ctx, "\nPress Enter to go on: "); err != nil {
				return err
			}
		}
	}
}

// add lets somebody in, asking by which of the two ways. It reports whether it did.
func (b clientBook) add(ctx context.Context, r core.ManageReply) (bool, error) {
	byCode := r.Codes
	if r.Codes && r.WhatsApp {
		fmt.Print("\nHow will they get in? The internet they get is the same.\n\n")
		n, err := pick(ctx, []string{
			"🔑 With an access code, for one device: you send it, they scan or paste it. Needs no WhatsApp",
			"💬 With WhatsApp, for up to 3 devices: you give their number here, they link the app to it",
		})
		if err != nil || n < 0 {
			return false, err
		}
		byCode = n == 0
	}
	question := "\nTheir WhatsApp number with the country code, like +5511999998888 (Enter to go back): "
	if byCode {
		question = "\nA name for the person or device, one short word (Enter to go back): "
	}
	for {
		who, err := ask(ctx, question)
		if err != nil || who == "" {
			return false, err
		}
		if number := core.Number(who); byCode != (number == "") {
			fmt.Println(map[bool]string{true: "That is a number. A name has a letter in it, like: maria", false: "That is not a whole number with its country code."}[byCode])
			continue
		} else if number != "" {
			who = "+" + number
		}
		fmt.Println()
		if err := b.change("add", who); err != nil {
			fmt.Println("❌", err)
			continue
		}
		return true, nil
	}
}

// edit offers what can be done with a client. It reports whether something was.
func (b clientBook) edit(ctx context.Context, p core.Person, r core.ManageReply) (bool, error) {
	if p.Admin && !b.owner {
		return false, fmt.Errorf("%s is an admin. Only the server's owner can change that, on the server or from its own WhatsApp number", p.Name)
	}
	if p.Name == r.Server {
		fmt.Printf("\n%s is the server's own WhatsApp account: devices linked to it always get in.\nLost one? First unlink it in WhatsApp > Linked devices.", p.Name)
		if !p.Code {
			fmt.Println()
			return true, nil
		}
		line, err := ask(ctx, " Then end the\naccess that its devices have by HTTPS and DNS: those still linked get it again by\nthemselves. End it now? (y/N): ")
		if err != nil || !strings.HasPrefix(strings.ToLower(line), "y") {
			return false, err
		}
		return true, b.change("remove", p.Name)
	}
	list, whats := []string{"📱 Connect a device: show how"}, []string{"show"}
	if !strings.HasPrefix(p.Name, "+") {
		list[0] = "📱 Connect a device: make a code"
		if r.WhatsApp {
			list, whats = append(list, "💬 Give them a WhatsApp number too, for up to 3 devices"), append(whats, "number")
		}
	}
	for _, phone := range p.Phones {
		if "+"+phone == r.Server { // nobody's to take away
			continue
		}
		list, whats = append(list, "🚫 Take away the number +"+phone), append(whats, "remove +"+phone)
	}
	for _, k := range p.Keys {
		list, whats = append(list, "🚫 Cut off "+keyText(k)), append(whats, "drop "+k.ID)
	}
	if p.Old {
		list, whats = append(list, "🔒 End the old code, which works on any number of devices"), append(whats, "end")
	}
	if b.owner {
		if p.Admin {
			list, whats = append(list, "⭐ No longer an admin"), append(whats, "user")
		} else {
			list, whats = append(list, "⭐ Make an admin: reaches the server itself (SSH), adds and removes clients"), append(whats, "admin")
		}
	}
	list, whats = append(list, "🚫 Remove"), append(whats, "remove")
	fmt.Printf("\n%s\n\n", p.Name)
	n, err := pick(ctx, list)
	if err != nil || n < 0 {
		return false, err
	}
	if whats[n] == "remove" {
		line, err := ask(ctx, fmt.Sprintf("\nRemove %s? All their devices are cut off. (y/N): ", p.Name))
		if err != nil || !strings.HasPrefix(strings.ToLower(line), "y") {
			return false, err
		}
	}
	what, who, _ := strings.Cut(whats[n], " ")
	if who == "" {
		who = p.Name
	}
	if what == "number" {
		number, err := ask(ctx, "\nTheir WhatsApp number with the country code, like +5511999998888 (Enter to go back): ")
		if err != nil || number == "" {
			return false, err
		}
		who += " " + number
	}
	fmt.Println()
	return true, b.change(what, who)
}

// pick lets the user choose from a list by number; -1 is going back.
func pick(ctx context.Context, list []string) (int, error) {
	for i, text := range list {
		fmt.Printf("  %d) %s\n", i+1, text)
	}
	for {
		line, err := ask(ctx, "\nType a number, or press Enter to go back: ")
		if err != nil || line == "" {
			return -1, err
		}
		if n, err := strconv.Atoi(line); err == nil && n >= 1 && n <= len(list) {
			return n - 1, nil
		}
	}
}

// ask asks for a line of text.
func ask(ctx context.Context, question string) (string, error) {
	fmt.Print(question)
	line, ok := answer(ctx)
	if !ok {
		fmt.Println()
		return "", unanswered(ctx)
	}
	return strings.TrimSpace(line), nil
}

// askByCode connects to the server with this computer's access code, for do to ask it
// about its clients. hangUp ends that.
func askByCode(ctx context.Context) (do func(what, who string) (core.ManageReply, error), hangUp func(), err error) {
	c := core.NewClient(nil, "")
	if err := c.SetDNS(*accessCode); err != nil {
		return nil, nil, err
	}
	if *dnsResolver != "" {
		c.SetResolvers(strings.Split(*dnsResolver, ","))
	}
	c.DNSDirect = *dnsDirect
	c.Model, _ = os.Hostname()
	c.Replace, c.Before, c.Joining = *replace, codeBeforeText(), joiningFile()
	up := make(chan struct{}, 1)
	c.OnState = func(state, detail string) {
		switch state {
		case "code":
			if err := keepCode(detail); err != nil {
				fmt.Fprintln(os.Stderr, "❌ This computer's access could not be saved:", err)
			}
		case "badcode":
			dropCode()
		case "up":
			select {
			case up <- struct{}{}:
			default:
			}
		}
	}
	fmt.Fprintln(os.Stderr, "Asking the server...")
	ctx, cancel := context.WithCancel(ctx)
	ended := make(chan error, 1)
	go func() { ended <- c.RunAuto(ctx, false) }()
	select {
	case <-up:
		return c.Manage, func() { cancel(); <-ended }, nil
	case err := <-ended:
		cancel()
		var no *core.JoinError
		if errors.As(err, &no) {
			return nil, nil, err // see useCode
		}
		return nil, nil, explain(c, err)
	case <-time.After(time.Minute):
		cancel()
		<-ended
		return nil, nil, errors.New("the server could not be reached with the access code. Connect first, and leave that running: sudo ./fresta client connect")
	}
}

// clientSocket is where the client that is running takes questions for the server, so that
// they go by the connection it has, whichever way that is.
func clientSocket() string { return filepath.Join(*dir, "client.sock") }

type question struct{ What, Who string }

type clientAnswer struct {
	Reply core.ManageReply
	Err   string
}

// answerOthers takes those questions until ctx ends. Without it they are asked over a
// connection of their own, so it is no harm if it cannot. Only this user can reach it.
func answerOthers(ctx context.Context, c *core.Client) {
	path := clientSocket()
	if other, err := net.Dial("unix", path); err == nil { // another client is running
		other.Close()
		return
	}
	_ = os.Remove(path) // left over from a run that was killed
	l, err := net.Listen("unix", path)
	if err != nil {
		return
	}
	defer context.AfterFunc(ctx, func() { l.Close() })()
	defer l.Close()
	if os.Chmod(path, 0o600) != nil {
		return
	}
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(time.Minute))
			var q question
			if json.NewDecoder(io.LimitReader(conn, 1<<10)).Decode(&q) != nil {
				return
			}
			r, err := c.Manage(q.What, q.Who)
			noteAdmin(q.What, r, err)
			a := clientAnswer{Reply: r}
			switch {
			case errors.Is(err, core.ErrDown):
				a.Err = "this computer's client is running, but has no connection right now; try again in a moment"
			case err != nil:
				a.Err = err.Error()
			}
			_ = json.NewEncoder(conn).Encode(a)
		}()
	}
}

// askRunning asks the server by way of the client that is running.
func askRunning(what, who string) (core.ManageReply, error) {
	var a clientAnswer
	conn, err := net.Dial("unix", clientSocket())
	if err != nil {
		return a.Reply, errors.New("the client that was running has ended; try again")
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	if err = json.NewEncoder(conn).Encode(question{what, who}); err == nil {
		err = json.NewDecoder(conn).Decode(&a)
	}
	switch {
	case err != nil:
		return a.Reply, errors.New("the client that is running did not answer; try again")
	case a.Err != "":
		return a.Reply, errors.New(a.Err)
	}
	return a.Reply, nil
}

// adminNote is a file that is there while this computer is known to be an admin's.
func adminNote() string { return filepath.Join(*dir, "admin") }

// noteAdmin takes note of whether the server let this computer manage the clients. The
// menu offers that only to admins; the server checks each time.
func noteAdmin(what string, r core.ManageReply, err error) {
	switch {
	case what == "me", what == "move", what == "drop": // anybody may
	case err == nil:
		_ = os.WriteFile(adminNote(), nil, 0o600)
	case r.Denied, errors.Is(err, core.ErrOldServer):
		_ = os.Remove(adminNote())
	}
}

// chat sends a command to the server as a WhatsApp message, and shows the answer.
func chat(ctx context.Context, words []string) error {
	if err := takeLogin(ctx); err != nil {
		return err
	}
	s, err := session(ctx, "client")
	if err != nil {
		return err
	}
	defer s.Close()
	rememberServer()
	text, err := s.Command(ctx, *target, strings.Join(words, " "))
	if err != nil {
		return err
	}
	fmt.Println(text)
	return nil
}

// login sets up or changes how this computer gets to its server: with an access code,
// with WhatsApp, or with both.
func login(ctx context.Context, which string) error {
	if *accessCode != "" { // given with -code
		if err := rememberCode(); err != nil {
			return err
		}
		return useCode(ctx)
	}
	if err := rememberCode(); err != nil {
		return err
	}
	for which == "" {
		code, whatsapp := "not set", "not linked"
		if host, _, ok := strings.Cut(*accessCode, "/"); ok {
			code = "✅ set, for " + host
		}
		if core.Linked(filepath.Join(*dir, "client.db")) {
			whatsapp = "✅ linked"
		}
		if !isTerminal(os.Stdin) {
			fmt.Printf("Access code: %s\nWhatsApp: %s\n", code, whatsapp)
			return nil
		}
		fmt.Print("\n🔑 How this computer gets in. One is enough; with both it works in more places.\n\n")
		n, err := pick(ctx, []string{"Access code   " + code, "WhatsApp      " + whatsapp})
		if err != nil || n < 0 {
			return err
		}
		if n == 1 {
			which = "whatsapp"
			break
		}
		if err := askCode(ctx); err != nil {
			return err
		}
	}
	if which != "whatsapp" {
		return errors.New("the commands are: ./fresta client login, ./fresta client login whatsapp, ./fresta client login -code ACCESS-CODE")
	}
	if err := takeLogin(ctx); err != nil {
		return err
	}
	s, err := session(ctx, "client")
	if err != nil {
		return err
	}
	defer s.Close()
	keepLater(ctx)
	fmt.Printf("✅ This computer is linked to +%s. Connect with: sudo ./fresta client connect\n", s.Phone())
	return nil
}

// askCode asks for an access code until it gets one or nothing, and saves it.
func askCode(ctx context.Context) error {
	for {
		line, err := ask(ctx, "Paste the access code (Enter to go back): ")
		if err != nil || line == "" {
			return err
		}
		old := *accessCode
		*accessCode = line
		if err := rememberCode(); err != nil {
			fmt.Println(err)
			*accessCode = old
			continue
		}
		if err := useCode(ctx); err != nil {
			fmt.Println("❌", err)
			*accessCode = old
			continue
		}
		return nil
	}
}

// noPlace says how to go on when a client has all the devices it may have.
func noPlace(no *core.JoinError) error {
	text := "all the places of this client are taken. To give this computer the place of one of its devices, run the same again with -replace and what is in front of it:"
	if codeBeforeText() != "" { // it goes on with that meanwhile
		dropCode()
		text = "all the places of this client are taken, so this computer keeps the access that it had. To give it the place of one of the client's devices, run the same again with the access code, and with -replace and what is in front of the device:"
	}
	for _, k := range no.Keys {
		text += "\n    " + k.ID + "  " + keyText(k)
	}
	return errors.New(text)
}

// useCode exchanges a code that works once at once, as it does not last long.
func useCode(ctx context.Context) error {
	if core.IsOnceCode(*accessCode) {
		_, hangUp, err := askByCode(ctx)
		var no *core.JoinError
		switch {
		case errors.As(err, &no) && no.Why == core.JoinFull:
			return noPlace(no)
		case errors.As(err, &no):
			return err
		case err != nil:
			fmt.Printf("The server could not be reached now, but the code is saved. Connect while it can still be used.\n(%v)\n", err)
			return nil
		}
		hangUp()
	}
	if running, err := net.Dial("unix", clientSocket()); err == nil {
		running.Close()
		fmt.Println("✅ This computer has access. The client that is running came in by what this replaces: stop it with Ctrl+C\n   and connect again with: sudo ./fresta client connect")
		return nil
	}
	fmt.Println("✅ This computer has access. Connect with: sudo ./fresta client connect")
	return nil
}
