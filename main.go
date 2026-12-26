// Command fresta tunnels internet traffic out of networks that let only
// WhatsApp through, or only DNS.
//
//	fresta                        choose from a menu
//	sudo fresta server install    set up the server and keep it running as a service
//	sudo fresta client connect    send this whole computer through the server
//	fresta help                   the other commands
package main

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mdp/qrterminal/v3"
	"github.com/rs/zerolog"
	"golang.org/x/term"

	"fresta/core"
)

// version is the number of this build, which build.sh raises.
//
//go:embed VERSION
var version string

func init() { version = strings.TrimSpace(version) }

var (
	dir      = flag.String("dir", defaultDir(), "`folder` of the settings and the WhatsApp login")
	mode     = flag.String("mode", "auto", "the `way` in: auto, https, dns, call, files or text (the last three by WhatsApp)")
	socks    = flag.String("socks", "", "offer a SOCKS5 proxy at this `address`, or just a port, for some programs only")
	target   = flag.String("server", "", "the server's WhatsApp `number`, if it is not yours (remembered)")
	httpPx   = flag.String("http", "", "the same with an HTTP proxy; 0.0.0.0:8080 shares it with the LAN")
	vpn      = flag.Bool("vpn", false, "send this whole computer through the tunnel also when there is a proxy")
	callOnly = flag.Bool("call-only", false, "do not speed up long downloads in a video call with WhatsApp files")
	debug    = flag.Bool("debug", false, "write a detailed log to a file in that folder")
)

func defaultDir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		return "."
	}
	return filepath.Join(base, "fresta")
}

func main() {
	flag.StringVar(&core.Congestion, "cc", core.Congestion, "congestion control in calls: bbr or cubic")
	flag.Usage = func() { usage(words) }
	flag.Parse()
	// Flags may come anywhere: "client connect -socks 1080" and "server clients add
	// maria -dir x" read as naturally as with the flags first. The words between them are the command and
	// what belongs to it.
	for rest := flag.Args(); len(rest) > 0; rest = flag.Args() {
		words = append(words, rest[0])
		_ = flag.CommandLine.Parse(rest[1:])
	}
	if len(words) > 0 && (words[0] == "server" || words[0] == "client") {
		side, words = words[0], words[1:]
	}
	if len(words) > 0 {
		command, words = words[0], words[1:]
	}
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	if !signal.Ignored(syscall.SIGHUP) { // the terminal was closed; nohup ignores that
		signal.Notify(sigs, syscall.SIGHUP)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-sigs
		cancel()
		// Leaving politely (telling the server, hanging up the call) is worth a
		// moment, never a wait: a second Ctrl+C, or a few seconds, ends it anyway.
		select {
		case <-sigs:
		case <-time.After(3 * time.Second):
		}
		lastResort()
		os.Exit(130)
	}()
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, bad.format(errColors, "fresta: "+err.Error()))
		if errors.Is(err, core.ErrUnlinked) {
			again := "./fresta client login"
			if command == "run" {
				again = wp() + " setup"
			}
			fmt.Fprintln(os.Stderr, paint(errColors, "", "To link it again: "+again))
		}
		// No link to WhatsApp: restarting cannot help, so a service must not loop.
		if errors.Is(err, errNotLinked) || errors.Is(err, core.ErrUnlinked) {
			os.Exit(exitNotLinked)
		}
		os.Exit(1)
	}
}

// command is what the program was asked to do, and side for which part: "server",
// "client", or "" if that was left out, as most commands belong to one of them only.
// They are the first words that are not flags; words are the ones after them.
var (
	side    string
	command string
	words   []string
)

// lastResort undoes what must not outlive the program (the VPN's routing rules)
// when it is ended without waiting for an orderly shutdown.
var lastResort = func() {}

func run(ctx context.Context) error {
	if runtime.GOOS != "linux" && (*vpn || command == "install" || command == "uninstall") {
		return errors.New("-vpn, install and uninstall work only on Linux. Here, use: ./fresta client connect (a SOCKS5 proxy) or ./fresta server run")
	}
	if h, ok := commandHelp[command]; ok && side != "" && h.side != side {
		return fmt.Errorf("%q is a command of the %[2]s: ./fresta %[2]s %[1]s", command, h.side)
	}
	switch command {
	case "":
		switch {
		case isTerminal(os.Stdin) && isTerminal(os.Stdout):
			return menu(ctx)
		case side == "server": // what the service of versions up to 0.1.28 runs
			return serve(ctx)
		}
		usage(nil)
		return nil
	case "help":
		usage(words)
		return nil
	case "run":
		return serve(ctx)
	case "connect":
		if *socks == "" && *httpPx == "" {
			if runtime.GOOS == "linux" {
				*vpn = true
			} else {
				*socks = "1080"
			}
		}
		*socks, *httpPx = localAddr(*socks), localAddr(*httpPx)
		if *vpn {
			if os.Geteuid() != 0 {
				return errors.New("sending this whole computer through the tunnel needs root: sudo ./fresta client connect\nFor some programs only, without root: ./fresta client connect -socks 1080")
			}
			if err := asInvokingUser(); err != nil {
				return err
			}
			// The tunnel's own connections must not be routed into the tunnel.
			core.SocketMark = vpnMark
		} else if err := asUser(); err != nil {
			return err
		}
		if onTerminal {
			showf("\n🌿 fresta %s\n\n", version)
		}
		return connect(ctx)
	case "clients", "manage":
		return clientsCommand(ctx, words)
	case "check":
		return check(ctx)
	case "undo-setup": // used by install and apply
		return undoSetup(configPath())
	case "ways": // used by install: the ways in that are ready, the ones wanted, and the address
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		host := ""
		if cfg.DNS != nil {
			host = cfg.DNS.IP
		}
		fmt.Printf("%s\n%s\n%s\n", strings.Join(serverWays(cfg), " "), strings.Join(offered(cfg), " "), host)
		return nil
	case "next":
		if done, err := viaService(ctx, "next"); done {
			return err
		}
		return nextSteps(ctx)
	case "install":
		return install(ctx, false)
	case "apply": // the last part of an install, see startApply
		return apply(ctx, slices.Contains(words, "watch"))
	case "setup":
		if _, err := os.Stat(svcUnit); err == nil && *dir == defaultDir() {
			return install(ctx, true) // the service has to start again with the new setup
		}
		if err := setup(ctx); err != nil {
			return err
		}
		if *dir != svcState { // else install goes on from here
			return nextSteps(ctx)
		}
		return nil
	case "login":
		if err := asUser(); err != nil {
			return err
		}
		return login(ctx, strings.Join(words, " "))
	case "keep": // called by the timer that keepLater makes
		return keep(ctx)
	case "uninstall":
		return uninstall(ctx)
	case "devices":
		return devices(ctx)
	case "ports":
		return portsCommand(ctx, words)
	}
	return fmt.Errorf("there is no command %q. See: ./fresta help", command)
}

// localAddr completes the address of a proxy given as a port only: for this computer alone.
func localAddr(addr string) string {
	if addr == "" || strings.Contains(addr, ":") {
		return addr
	}
	return "127.0.0.1:" + addr
}

// asUser makes a client's command use the files of the person who typed it, also when
// they put sudo before it: root's own would be a second client, which -vpn never uses.
func asUser() error {
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		return asInvokingUser()
	}
	return nil
}

func logger(role string) zerolog.Logger {
	zerolog.TimeFieldFormat = "15:04:05.000"
	console := zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: "15:04:05"}
	if !*debug {
		return zerolog.New(ownOnly{console}).Level(zerolog.ErrorLevel).With().Timestamp().Logger()
	}
	f, err := os.OpenFile(filepath.Join(*dir, role+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fresta: debug log:", err)
		os.Exit(1)
	}
	return zerolog.New(zerolog.MultiLevelWriter(
		&zerolog.FilteredLevelWriter{Writer: zerolog.LevelWriterAdapter{Writer: console}, Level: zerolog.InfoLevel}, f,
	)).Level(zerolog.DebugLevel).With().Timestamp().Logger()
}

// ownOnly drops the WhatsApp library's log lines. Its errors are mostly about
// features this program does not use (chat settings sync and the like), and on
// the console they read as if something were broken. -debug keeps them.
type ownOnly struct{ w io.Writer }

func (o ownOnly) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"sublogger"`)) {
		return len(p), nil
	}
	return o.w.Write(p)
}

// nextLine waits for one line of standard input, until stop. ok is false if there
// is none. A line is read only when somebody asks, as it could be meant for a
// program that this one runs; and the read of who stopped waiting is taken over
// by the next, so no line is lost.
func nextLine(stop <-chan struct{}) (line string, ok bool) {
	stdinMu.Lock()
	if stdinRead == nil {
		stdinRead = make(chan string, 1)
		go func(read chan<- string) {
			if stdin.Scan() {
				read <- strings.TrimSpace(stdin.Text())
			} else {
				close(read)
			}
		}(stdinRead)
	}
	read := stdinRead
	stdinMu.Unlock()
	select {
	case line, ok = <-read:
		if ok { // else input has ended, and it stays closed
			stdinMu.Lock()
			stdinRead = nil
			stdinMu.Unlock()
		}
		return line, ok
	case <-stop:
		return "", false
	}
}

var (
	stdin     = bufio.NewScanner(os.Stdin)
	stdinMu   sync.Mutex
	stdinRead chan string // the read under way
)

// answer waits for one line typed by the user. ok is false when there will be
// none: input ended, or the program is being stopped. Callers then change nothing.
func answer(ctx context.Context) (line string, ok bool) { return nextLine(ctx.Done()) }

// unanswered is the error for a prompt that got no answer: nothing to say if
// the user is leaving, a plain statement otherwise (input ended).
func unanswered(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.New("no answer; nothing was changed")
}

// errNotLinked is how a server started without a terminal reports that it has
// no WhatsApp link; its exit status tells systemd not to restart it in a loop.
var errNotLinked = errors.New("not set up yet (or WhatsApp was removed from Linked devices), and there is no terminal to do it from. Server: sudo fresta server setup. Client: run it in a terminal")

const exitNotLinked = 3

// The ways in, as the owner of a server is asked about them.
var wayNames = map[string]string{core.WayHTTPS: "HTTPS", core.WayWhatsApp: "WhatsApp", core.WayDNS: "DNS"}

func namesOf(ways []string) string {
	var names []string
	for _, w := range ways {
		names = append(names, wayNames[w])
	}
	return strings.Join(names, ", ")
}

// offered returns the ways the owner of the server wants; serverWays those of
// them that are ready to be used.
func offered(cfg *core.ServerConfig) []string {
	if cfg.Ways != nil {
		return cfg.Ways
	}
	return serverWays(cfg)
}

func serverWays(cfg *core.ServerConfig) []string {
	var ways []string
	for _, w := range []string{core.WayHTTPS, core.WayWhatsApp, core.WayDNS} {
		if cfg.Offers(w) && (w != core.WayWhatsApp || core.Linked(filepath.Join(*dir, "server.db"))) {
			ways = append(ways, w)
		}
	}
	return ways
}

// parseWays reads an answer such as "1", "1,3" or "2 3". ok is false if it is
// anything else.
func parseWays(line string) (ways []string, ok bool) {
	for i, w := range []string{core.WayHTTPS, core.WayWhatsApp, core.WayDNS} {
		if strings.Contains(line, string(rune('1'+i))) {
			ways = append(ways, w)
		}
	}
	return ways, len(ways) > 0 && strings.Trim(line, "123, ") == ""
}

// askWays asks by which ways clients are to reach the server. have are the ones
// it has now, and picked says that the answer was not just to keep them.
func askWays(ctx context.Context, have []string) (ways []string, picked bool, err error) {
	show(`
How should clients reach this server? They use the fastest way that works where
they are, so the more you offer, the more places it works from.

  1) HTTPS      Straight to this server, on port 443. The fastest. Needs nothing.
  2) WhatsApp   For networks where only WhatsApp works. Needs a WhatsApp number,
                preferably a spare one: WhatsApp may ban it for this use.
  3) DNS        For networks where not even WhatsApp works. Slow. Needs a domain
                name you own, preferably a short one.

`)
	prompt := "Press Enter for all of them (recommended), or type the ones you want, like 1,2: "
	keep := []string{core.WayHTTPS, core.WayWhatsApp, core.WayDNS}
	if len(have) > 0 {
		prompt = "Now: " + namesOf(have) + ". Press Enter to change nothing, or type all the ones you want,\nlike 1,2,3 (the same ones again, to change the domain or the address): "
		keep = have
	}
	for {
		show(prompt)
		line, ok := answer(ctx)
		if !ok {
			return nil, false, unanswered(ctx)
		}
		if line == "" {
			return keep, len(have) == 0, nil
		}
		if ways, ok := parseWays(line); ok {
			return ways, true, nil
		}
	}
}

// setup asks how the server is to be reached, and for what that needs. Run
// again it offers what is there already, and changes only what is typed.
func setup(ctx context.Context) error {
	if !isTerminal(os.Stdin) {
		return errors.New("the setup asks questions: run it in a terminal")
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ways, picked, err := askWays(ctx, offered(cfg))
	if err != nil {
		return err
	}
	dns := slices.Contains(ways, core.WayDNS)
	if (dns || slices.Contains(ways, core.WayHTTPS)) && (picked || cfg.DNS == nil) {
		if err := codesSetup(ctx, cfg.DNS, dns); err != nil {
			return err
		}
	}
	if err := core.EditServerConfig(configPath(), func(cfg *core.ServerConfig) error {
		cfg.Ways = ways
		return nil
	}); err != nil {
		return err
	}
	// The service may be running, with this session if it is linked.
	if slices.Contains(ways, core.WayWhatsApp) && !core.Linked(filepath.Join(*dir, "server.db")) {
		s, err := session(ctx, "server")
		if err != nil {
			return fmt.Errorf("WhatsApp: %w", err)
		}
		s.Close()
	}
	return nil
}

// serve runs the server in the foreground, by every way it is set up for,
// asking how to set it up if this is the first run.
func serve(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ways := serverWays(cfg)
	if len(ways) == 0 {
		if !isTerminal(os.Stdin) {
			return errNotLinked
		}
		if err := setup(ctx); err != nil {
			return err
		}
		if err := nextSteps(ctx); err != nil {
			return err
		}
		if cfg, err = loadConfig(); err != nil {
			return err
		}
		ways = serverWays(cfg)
	}
	whatsapp, https, dns := slices.Contains(ways, core.WayWhatsApp), slices.Contains(ways, core.WayHTTPS), slices.Contains(ways, core.WayDNS)
	if !whatsapp && slices.Contains(cfg.Ways, core.WayWhatsApp) {
		say(bad, "WhatsApp is not linked (any more), so clients cannot come in that way. To link it: %s setup", wp())
	}
	var s *core.Session
	if whatsapp && !https && !dns {
		if s, err = session(ctx, "server"); err != nil {
			return err // the service is started again until it works
		}
	}
	sv, err := core.NewServer(ctx, configPath())
	if err != nil {
		return err
	}
	defer sv.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type ended struct {
		way string
		err error
	}
	done := make(chan ended, 2)
	running := 0
	serveWhatsApp := func() error {
		// People with an access code do not wait for this, nor lose their way in with it:
		// reaching WhatsApp can take a minute, or fail.
		for said := ""; s == nil; {
			var err error
			if s, err = session(ctx, "server"); err == nil {
				break
			}
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case errors.Is(err, errNotLinked), errors.Is(err, core.ErrUnlinked):
				return fmt.Errorf("%w\nTo set it up again: %s setup", err, wp())
			case said != err.Error():
				said = err.Error()
				say(bad, "WhatsApp did not start: %v\nTrying again every minute.", err)
			}
			if !wait(ctx, time.Minute) {
				return ctx.Err()
			}
		}
		defer s.Close()
		others := "Other numbers are refused until you add them as clients."
		if n := len(cfg.Allowed) + len(cfg.Admins) + len(cfg.Phones); n > 0 {
			others = fmt.Sprintf("Other numbers that may connect: %d.", n)
		}
		manager := "the chat with yourself"
		if len(cfg.Admins) > 0 {
			manager += fmt.Sprintf(", or from +%s in a chat with this number", strings.Join(cfg.Admins, ", +"))
		}
		say(good, "\nWhatsApp: serving on number +%s. No firewall ports are needed for this.\n  Clients linked to the same number connect on their own.\n  %s\n  Manage it from WhatsApp: write /help in %s.", s.Phone(), others, manager)
		return sv.ServeWhatsApp(ctx, s)
	}
	codeWays, listen, direct := []string{}, func() []string { return nil }, []string(nil)
	if https {
		codeWays, direct = append(codeWays, core.WayHTTPS), []string{core.DirectListenAddr}
	}
	if dns {
		codeWays, listen = append(codeWays, core.WayDNS), dnsListenAddrs
	}
	serveCodes := func() error {
		for said := ""; ; {
			err := sv.ServeDNS(ctx, listen, direct, func(serving []string, failed error) {
				said = ""
				say(good, "\n%s: serving on %s.\n  Clients with an access code: %d. See them: %s clients     Test: %[4]s check", namesOf(codeWays), strings.Join(serving, ", "), len(cfg.DNS.Users), wp())
				if failed != nil {
					say(warn, "Not everywhere: %v", failed)
				}
			})
			if ctx.Err() != nil || errors.Is(err, os.ErrPermission) {
				return err
			}
			// Another program may hold the port for now, or the machine may have
			// no address yet, right after it started.
			if said != err.Error() {
				said = err.Error()
				say(bad, "%s: not running: %v\nTrying again every minute.", namesOf(codeWays), err)
			}
			if !wait(ctx, time.Minute) {
				return ctx.Err()
			}
		}
	}
	if whatsapp {
		running++
		go func() { done <- ended{"WhatsApp", serveWhatsApp()} }()
	}
	if https || dns {
		running++
		go func() { done <- ended{namesOf(codeWays), serveCodes()} }()
	}
	go watchClients(ctx, sv)
	// One way failing does not take the other down with it.
	var last error
	for ; running > 0; running-- {
		e := <-done
		if ctx.Err() != nil {
			last = ctx.Err() // and let the other one end properly too
			continue
		}
		last = fmt.Errorf("%s: %w", e.way, e.err)
		hint := ""
		if errors.Is(e.err, os.ErrPermission) {
			hint = fmt.Sprintf("\nOnly root can use these ports. Install it as a service, which takes this setup over:\n    sudo ./fresta -dir %[1]s server install\nor run it in the terminal as root:\n    sudo ./fresta -dir %[1]s server run", *dir)
		}
		say(bad, "%s stopped: %v%s", e.way, e.err, hint)
	}
	return last
}

// wait lets d pass; it reports false if ctx ends first.
func wait(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// connect runs the client by whichever ways it has, asking on the first run.
func connect(ctx context.Context) error {
	if err := rememberCode(); err != nil {
		return err
	}
	var err error
	whatsapp := core.Linked(filepath.Join(*dir, "client.db"))
	switch *mode {
	case "https", "dns":
		if *accessCode == "" {
			return errors.New("this mode needs the server's access code: ./fresta client login -code ACCESS-CODE")
		}
		whatsapp = false
	case "call", "files", "text":
		whatsapp = true
	case "auto":
		if !whatsapp && *accessCode == "" {
			if !isTerminal(os.Stdin) {
				return errNotLinked
			}
			if whatsapp, err = askClientWay(ctx); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown mode %q: it is auto, https, dns, call, files or text", *mode)
	}
	var s *core.Session
	if whatsapp {
		// In automatic mode WhatsApp is connected to only when its turn comes.
		if err = takeLogin(ctx); err == nil { // until this program ends
			s, err = openSession(ctx, "client", *mode != "auto")
		}
		if err != nil {
			if *accessCode == "" || *mode != "auto" || ctx.Err() != nil {
				return err
			}
			showf("⚠️  WhatsApp cannot be used (%v); going on with the access code.\n", err)
			s = nil
		} else {
			defer s.Close()
			keepLater(ctx)
		}
	}
	return client(ctx, s)
}

// takeLogin waits a moment for this computer's WhatsApp login to be free: the timer that
// keeps it alive is soon done, a client that is connected is not. WhatsApp throws out the
// first of two connections with one login.
func takeLogin(ctx context.Context) error {
	for range 20 {
		if lockLogin() {
			return nil
		}
		if !wait(ctx, 500*time.Millisecond) {
			return ctx.Err()
		}
	}
	return errors.New("another fresta that is running on this computer has its WhatsApp login. Stop that one first")
}

// askClientWay asks a new client how it reaches its server, and takes the
// access code if that is the way. It reports whether WhatsApp was chosen.
func askClientWay(ctx context.Context) (whatsapp bool, err error) {
	show(`
How does this computer reach your server?

  1) Access code   From the server (sudo fresta server clients). It looks like
                   t.example.com/abcd2345... or 203.0.113.7/abcd2345...
  2) WhatsApp      This computer gets linked to the WhatsApp number the server
                   is linked to, in the next step.

With both, it works in more places. To add the other one later: ./fresta client login

`)
	for {
		show("Choose 1 or 2: ")
		line, ok := answer(ctx)
		if !ok {
			return false, unanswered(ctx)
		}
		switch strings.TrimSpace(line) {
		case "2":
			return true, nil
		case "1":
			if err := askCode(ctx); err != nil || *accessCode != "" {
				return false, err
			}
		}
	}
}

// session opens the role's session, connected, walking the user through linking
// WhatsApp if this is the first run.
func session(ctx context.Context, role string) (*core.Session, error) {
	return openSession(ctx, role, true)
}

// openSession is session; without connect a session that is linked already is
// not connected yet.
func openSession(ctx context.Context, role string, connect bool) (*core.Session, error) {
	// The session database holds the WhatsApp keys: owner-only.
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(*dir, 0o700); err != nil {
		return nil, err
	}
	s, err := core.Open(ctx, filepath.Join(*dir, role+".db"), logger(role))
	if err != nil {
		return nil, err
	}
	if s.Paired() {
		if !connect {
			return s, nil
		}
		err := s.Connect(ctx)
		if err == nil {
			return s, nil
		}
		s.Discard() // a server tries again for as long as it takes
		if !errors.Is(err, core.ErrUnlinked) || role != "client" || !isTerminal(os.Stdin) {
			return nil, err
		}
		showln("WhatsApp had removed this computer from its linked devices, so it is linked anew.")
		if s, err = core.Open(ctx, filepath.Join(*dir, role+".db"), logger(role)); err != nil {
			return nil, err
		}
	}
	// Linking needs a person. Started by systemd there is none, and retrying
	// forever would only pester WhatsApp for codes nobody reads.
	if !isTerminal(os.Stdin) {
		s.Discard()
		return nil, errNotLinked
	}
	if err := link(ctx, s, role); err != nil {
		s.Discard()
		return nil, err
	}
	return s, nil
}

const steps = `  1. Open WhatsApp
  2. Android: tap the three dots, then "Linked devices"
     iPhone:  tap "Settings", then "Linked devices"
  3. Tap "Link a device"`

// drawQR prints a QR code as small as a terminal can draw it and a phone still
// read it: half a character per square, the thinnest margin.
func drawQR(text string) {
	qrterminal.GenerateWithConfig(text, qrterminal.Config{
		Level: qrterminal.L, Writer: os.Stdout, HalfBlocks: true, QuietZone: 1,
	})
}

// link is the first-run wizard. It shows a QR code to scan, which needs nothing
// typed; whoever cannot scan types the number instead and gets a code to enter
// on the phone.
func link(ctx context.Context, s *core.Session, role string) error {
	showln(tint(bold+cyan, "\nLinking WhatsApp"))
	show(`
Warning: WhatsApp does not allow this kind of use and may ban the number.
Use it at your own risk, preferably with a number you can afford to lose.

This machine is linked to a WhatsApp account the way WhatsApp Web is.
`)
	if role == "server" {
		showln("Use the same WhatsApp number as the phone that will connect (simplest),\nor a second number kept only for this server.")
	} else {
		showln("\nOnly use a server you run yourself or fully trust. A server on your own\nnumber is linked to your WhatsApp, like this machine, and could read your\nmessages. A server on someone else's number can see which sites you visit,\nas any VPN can.")
	}
	for ctx.Err() == nil {
		showf("\nOn the phone that has the WhatsApp number:\n%s\n  4. Scan this code:\n\n", steps)
		phones := make(chan string, 1)
		done := make(chan struct{})
		go func() { // a number typed while the QR code shows switches to a typed code
			for {
				line, ok := nextLine(done)
				if !ok {
					return
				}
				if strings.Count(line, "")-1 >= 8 {
					phones <- line
					return
				}
			}
		}()
		first := true
		err := s.Link(ctx, func(qr string) {
			if !first {
				show("\nThat code expired. Scan this one:\n\n")
			}
			drawQR(qr)
			// It holds far more than an access code does, and squares that are any
			// smaller, or not square, are not read by phones.
			if _, lines, err := term.GetSize(int(os.Stdout.Fd())); err == nil && lines < 36 {
				show("\nDoes it not fit? Make the text of this window smaller, usually with Ctrl and -.\n")
			}
			if first {
				show("\nCannot scan it? Type the WhatsApp number with country code (like\n+5511999998888) and press Enter to get a code to type on the phone instead.\n")
			}
			first = false
		}, phones, func(code string) {
			showf("\n    Linking code:   %s     (valid for about 2 minutes)\n\nOn the phone, at step 3, tap \"Link with phone number instead\" and type the code.\n\nWaiting for the code to be entered...\n", tint(bold+magenta, code))
		})
		close(done)
		if err == nil {
			showf("\n✅ Linked to +%s.\n\n", s.Phone())
			if role == "client" && *accessCode == "" {
				_ = os.Remove(givenCode()) // a new login gets a key, whatever became of an earlier one
				fetchKey(ctx, s)
			}
			return nil
		}
		if ctx.Err() != nil {
			break
		}
		showf("\nThat did not work (%v).\nPress Enter to try again, or Ctrl+C to stop. ", err)
		if _, ok := answer(ctx); !ok {
			return errors.New("linking cancelled")
		}
	}
	return ctx.Err()
}

// fetchKey gets this computer its own access right after WhatsApp was linked, so that it
// has every way to connect from the start.
func fetchKey(ctx context.Context, s *core.Session) {
	rememberServer()
	c := core.NewClient(s, *target)
	c.Joining = joiningFile()
	c.Model, _ = os.Hostname()
	c.OnState = func(state, detail string) {
		if state != "code" {
			return
		}
		if err := keepCode(detail); err != nil {
			say(bad, "This computer has got its access, but it could not be saved: %v.", err)
		}
	}
	say(going, "Getting this computer's own access to the server...")
	if c.FetchKey(ctx); *accessCode != "" {
		say(good, "This computer now has its own access to the server, by every way that it offers.")
	} else {
		say(going, "Not yet: it comes with the first connection by WhatsApp.")
	}
	fmt.Println()
}

func client(ctx context.Context, s *core.Session) error {
	rememberServer()
	c := core.NewClient(s, *target)
	c.TakeCode, c.Replace, c.Before, c.Joining = takesCode(), *replace, codeBeforeText(), joiningFile()
	c.Model, _ = os.Hostname()
	c.CallOnly = *callOnly
	if *accessCode != "" {
		if err := c.SetDNS(*accessCode); err != nil {
			return err
		}
		if *dnsResolver != "" {
			c.SetResolvers(strings.Split(*dnsResolver, ","))
		}
		c.DNSDirect = *dnsDirect
	}
	tested, trying := false, ""
	var askAdmin sync.Once
	// What the last line of the screen says the connection is doing.
	var status atomic.Value
	status.Store("connecting...")
	c.OnState = func(state, detail string) {
		switch state {
		case "connecting":
			status.Store("connecting (" + modeNames[core.Mode(detail)] + ")...")
			if detail != trying {
				trying = detail
				say(going, "%s", tryText[core.Mode(detail)])
			}
		case "fallback":
			say(warn, "That did not work: %s.", detail)
		case "up":
			status.Store("connected (" + modeNames[core.Mode(detail)] + ")")
			how := modeNames[core.Mode(detail)]
			if detail == string(core.ModeHTTPS) || detail == string(core.ModeDNS) {
				how += ", " + dnsLevelText(c.DNSLevel())
			}
			say(good, "Connected (%s).", how)
			if detail == string(core.ModeCall) && *callOnly {
				say(going, "Long downloads go by the call alone, because of -call-only.")
			}
			go askAdmin.Do(func() { r, err := c.Manage("list", ""); noteAdmin("list", r, err) })
			// Not over a slow path (text mode, DNS through a resolver): the test
			// fills the line for seconds, and there it is the whole line.
			slow := detail == string(core.ModeText) || (detail == string(core.ModeDNS) && c.DNSLevel() != core.LevelPort53)
			if !tested && !slow {
				tested = true
				go func() {
					if res, err := c.SpeedTest(ctx, false); err == nil {
						say(tell, "Speed: download %s, upload %s, delay %s", tint(bold, fmt.Sprintf("%.1f Mbps", res.DownMbps)),
							tint(bold, fmt.Sprintf("%.1f Mbps", res.UpMbps)), tint(bold, fmt.Sprintf("%d ms", res.PingMs)))
					}
				}()
			}
		case "reconnecting":
			status.Store("reconnecting...")
			if why, ok := strings.CutPrefix(detail, core.NoWhatsApp); ok {
				say(warn, "WhatsApp cannot be reached (%s); trying again...", why)
			} else {
				say(warn, "Not connected (%s); reconnecting...", detail)
			}
		case "code":
			if err := keepCode(detail); err != nil {
				say(bad, "This computer has got its access, but it could not be saved: %v. The next time it needs a new code.", err)
			} else {
				say(good, "This computer now has its own access to the server, by every way that it offers.")
			}
		case "badcode":
			dropCode()
			say(bad, "The access code was not taken: %v.", &core.JoinError{Why: detail})
		case "files":
			switch detail {
			case "on":
				say(good, "Faster downloads are on: long ones also travel as WhatsApp files, beside the call.")
			case "work":
				say(good, "Files get through on this network, so long downloads are faster now.")
			case "fail":
				say(warn, "Files do not get through here now, so long downloads go by the call alone.")
			}
		case "notice":
			switch detail {
			case "update-server":
				say(warn, "The server runs an older version than this client. Update the server: some things may not work until you do.")
			case "update-client":
				say(warn, "This client is older than the server. Update the client: some things may not work until you do.")
			case "ask-number":
				say(warn, "The WhatsApp number of this computer is not let in, so only its own access is used. To use WhatsApp too, ask an admin of the server to add the number.")
			case "unlinked":
				say(warn, "WhatsApp: %v.\nTo do that: ./fresta client login    Until then only the access code is used.", core.ErrUnlinked)
			}
		}
	}
	go usageLine(ctx, c, &status)
	go c.WatchNetwork(ctx)
	go answerOthers(ctx, c)
	if *socks != "" {
		l, err := net.Listen("tcp", *socks)
		if err != nil {
			return fmt.Errorf("cannot offer the SOCKS5 proxy on %s (%v). Is another client running? Or choose another port: -socks 1081", *socks, err)
		}
		go c.ServeSOCKS(ctx, core.LocalOnly(l))
		say(tell, "SOCKS5 proxy, for the programs you set to use it: %s", *socks)
	}
	if *httpPx != "" {
		hl, err := net.Listen("tcp", *httpPx)
		if err != nil {
			return err
		}
		go c.ServeHTTPProxy(ctx, hl)
		say(tell, "HTTP proxy: %s", *httpPx)
	}
	if *vpn {
		down, err := vpnUp(ctx, c)
		if err != nil {
			return err
		}
		defer down()
		lastResort = func() { vpnRules("del") }
		say(good, "VPN on: everything on this machine now goes through the tunnel.")
	}

	switch *mode {
	case "auto":
	default:
		return explain(c, c.Run(ctx, core.Mode(*mode)))
	}
	return explain(c, c.RunAuto(ctx, false))
}

// modeNames are the ways to connect as the user knows them.
var modeNames = map[core.Mode]string{
	core.ModeCall: "WhatsApp video call", core.ModeFiles: "WhatsApp files", core.ModeText: "WhatsApp messages",
	core.ModeHTTPS: "HTTPS", core.ModeDNS: "DNS",
}

// tryText says what the client is about to try.
var tryText = map[core.Mode]string{
	core.ModeCall:  "Connecting through a WhatsApp video call...",
	core.ModeFiles: "Connecting through WhatsApp files: good download speed, but every action starts a few seconds late...",
	core.ModeText:  "Connecting through WhatsApp messages: slow (well under 1 Mbps), but works wherever WhatsApp chat works...",
	core.ModeHTTPS: "Connecting straight to the server...",
	core.ModeDNS:   "Connecting by DNS: this can take half a minute...",
}

// explain adds to the reason why no way to the server worked what the user can do.
func explain(c *core.Client, err error) error {
	var un *core.UnavailableError
	var no *core.JoinError
	switch {
	case errors.As(err, &no) && no.Why == core.JoinFull:
		return noPlace(no)
	case errors.As(err, &no) && no.Why == core.JoinGone:
		over := *accessCode
		if core.IsOnceCode(over) { // a new one that is still to be used
			over = codeBeforeText()
		}
		for _, f := range []string{givenCode(), codeBefore(), *dir + "/dns"} {
			// Another run may have got a new key meanwhile.
			if b, err := os.ReadFile(f); err == nil && strings.TrimSpace(string(b)) == over {
				_ = os.Remove(f)
			}
		}
		return fmt.Errorf("%w. To get in again, ask for a new code. With an approved WhatsApp number, just connect again", err)
	case !errors.As(err, &un):
		return err
	case un.Mode == core.ModeDNS || un.Mode == core.ModeHTTPS:
		return fmt.Errorf("%s.\nThings to check:\n  - the access code is the whole line you were given, and was used in time;\n  - on the server, \"sudo fresta server check\" says that clients can get in;\n  - this network lets anything out at all (try: nslookup example.com)", un.Reason)
	case un.NoAnswer:
		return fmt.Errorf("%s.\nCheck that the server is running and up to date. If it is on another number: that the number is right, and that its owner added yours as a client", un.Reason)
	case un.Mode == core.ModeCall && !c.OwnNumber():
		return fmt.Errorf("video calls do not work on this network (%s), and %v", un.Reason, core.ErrOwnNumberOnly)
	}
	return err
}

// watchClients shows a running server's clients. On a terminal it keeps a live
// table (see deviceLines). Elsewhere (a service's log) it writes a line when a
// client connects or leaves, and tells "fresta server devices" about them.
func watchClients(ctx context.Context, s *core.Server) {
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	last := map[string]core.ClientInfo{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		clients := s.Clients()
		if onTerminal {
			screenMu.Lock()
			redraw(&tableLines, deviceLines(clients, last))
			screenMu.Unlock()
			continue
		}
		if run := os.Getenv("RUNTIME_DIRECTORY"); run != "" {
			saveDevices(run, clients)
		}
		for _, c := range clients {
			switch was := last[c.Who]; {
			case c.Connected && !was.Connected:
				showf("connected: %s, %s\n", c.Who, c.How)
			case !c.Connected && was.Connected:
				showf("disconnected: %s (since start: down %s, up %s)\n", c.Who, amount(c.Down), amount(c.Up))
			}
			last[c.Who] = c
		}
	}
}

// rememberServer saves the server's number when it is given on the command
// line, and recalls it when it is not.
func rememberServer() {
	saved := filepath.Join(*dir, "server")
	if *target != "" {
		if err := os.WriteFile(saved, []byte(*target+"\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "fresta: could not remember the server:", err)
		}
		return
	}
	if b, err := os.ReadFile(saved); err == nil {
		*target, _, _ = strings.Cut(string(b), "\n")
	}
}

// The screen: messages scroll, and on a terminal a live usage line (a client's) or
// table of who is connected (a server's) stays under them.
var (
	screenMu   sync.Mutex
	statusLine string
	tableLines int // how many the table has now
	onTerminal = isTerminal(os.Stdout)
)

// isTerminal reports whether f is a terminal with a person at it, as opposed to
// a pipe, a file, or the /dev/null a service gets.
func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// say prints a message about what goes on.
func say(k kind, format string, a ...any) {
	screenMu.Lock()
	defer screenMu.Unlock()
	if onTerminal {
		wipe(&tableLines)     // it is drawn again below the message, a moment later
		fmt.Print("\r\033[K") // clear the usage line; it is redrawn below the message
	}
	fmt.Println(k.format(outColors, fmt.Sprintf(format, a...)))
	if onTerminal {
		show(statusLine)
	}
}

// usageLine redraws the usage line once a second: current rates, and the data used
// since the client started.
func usageLine(ctx context.Context, c *core.Client, status *atomic.Value) {
	if !onTerminal {
		return
	}
	start := time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var lastUp, lastDown int64
	for {
		select {
		case <-ctx.Done():
			fmt.Println()
			return
		case <-tick.C:
		}
		u, d := c.Up.Load(), c.Down.Load()
		// The state comes first, in words; "down" and "up" would read as one.
		state, _ := status.Load().(string)
		dot := yellow
		if strings.HasPrefix(state, "connected") {
			dot = green
			if c.WithFiles() {
				state = strings.TrimSuffix(state, ")") + " + files)"
			}
		}
		arrows := func(down, up string) string { return tint(cyan, "↓ "+down) + "  " + tint(magenta, "↑ "+up) }
		line := fit(screenWidth(), tint(dot, "● "+state), tint(grey, "now ")+arrows(rate(d-lastDown), rate(u-lastUp)),
			tint(grey, fmt.Sprintf("used ↓ %s  ↑ %s", amount(d), amount(u))), tint(grey, "running "+time.Since(start).Round(time.Second).String()))
		lastUp, lastDown = u, d
		screenMu.Lock()
		statusLine = line
		fmt.Print("\r\033[K" + line)
		screenMu.Unlock()
	}
}

func rate(bytesPerSecond int64) string {
	if bits := float64(bytesPerSecond) * 8; bits >= 1e6 {
		return fmt.Sprintf("%.1f Mbps", bits/1e6)
	} else {
		return fmt.Sprintf("%.0f kbps", bits/1e3)
	}
}

func amount(bytes int64) string {
	switch {
	case bytes >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(bytes)/(1<<30))
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(bytes)/(1<<20))
	}
	return fmt.Sprintf("%d KB", bytes>>10)
}

func configPath() string { return filepath.Join(*dir, "server.json") }

func loadConfig() (*core.ServerConfig, error) { return core.LoadServerConfig(configPath()) }

const unit = `[Unit]
Description=fresta tunnel server
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/fresta -dir /var/lib/fresta server run
Restart=always
RestartSec=5
RestartPreventExitStatus=3
User=fresta
# Clients with an access code come in on ports 53 and 443: allowed to this user,
# and let in through this machine's firewall while the service runs (the ones
# the setup needs; both lines run as root).
AmbientCapabilities=CAP_NET_BIND_SERVICE
ExecStartPre=+/bin/sh -c 'for p in PORTS; do iptables -w 5 -C INPUT -p $$p -j ACCEPT 2>/dev/null || { iptables -w 5 -I INPUT -p $$p -j ACCEPT && echo "$$p" >>/run/fresta-ports; }; done; true'
ExecStopPost=+/bin/sh -c '[ -f /run/fresta-ports ] && while read -r p; do iptables -w 5 -D INPUT -p $$p -j ACCEPT; done </run/fresta-ports; rm -f /run/fresta-ports; true'
SHARE53RuntimeDirectory=fresta
RuntimeDirectoryMode=0700
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=/var/lib/fresta
# Should somebody ever break into the program, this is all they get: no other
# privileges, devices or kernel interfaces, and not all of the memory.
UMask=0077
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
MemoryMax=70%
PrivateDevices=yes
ProtectClock=yes
ProtectControlGroups=yes
ProtectHostname=yes
ProtectKernelLogs=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectProc=invisible
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service

[Install]
WantedBy=multi-user.target
`

// unitShare is for a server that offers DNS, see sharePort53.
const unitShare = `ExecStartPre=-+/usr/local/bin/fresta ports open
ExecStopPost=-+/usr/local/bin/fresta ports close
`

const (
	svcBin   = "/usr/local/bin/fresta"
	svcState = "/var/lib/fresta"
	svcUnit  = "/etc/systemd/system/fresta.service"
)

func sh(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// findSetup looks for a server that was set up by running it without installing
// it, by the user who runs sudo or by root, under this program's name or its
// earlier one. With -dir it looks only there.
func findSetup() string {
	places := []string{*dir}
	if *dir == defaultDir() {
		homes := []string{"/root"}
		if u, err := user.LookupId(os.Getenv("SUDO_UID")); err == nil {
			homes = append([]string{u.HomeDir}, homes...)
		}
		for _, home := range homes {
			places = append(places, filepath.Join(home, ".config/fresta"), filepath.Join(home, ".config/whatsproxy"))
		}
	}
	for _, place := range places {
		for _, name := range []string{"server.db", "server.json"} {
			if _, err := os.Lstat(filepath.Join(place, name)); err == nil {
				return place
			}
		}
	}
	return ""
}

// inUse returns the process that has the file open, or "".
func inUse(path string) string {
	fds, _ := filepath.Glob("/proc/[0-9]*/fd/*")
	for _, fd := range fds {
		if to, err := os.Readlink(fd); err == nil && to == path {
			return strings.Split(fd, "/")[2]
		}
	}
	return ""
}

// adopt offers to take over the setup findSetup finds. It moves the files: two
// servers with one WhatsApp session would break it.
func adopt(ctx context.Context) error {
	from := findSetup()
	if from == "" {
		return nil
	}
	showf("Found a server setup in %s.\nUse it for the service, so nothing has to be linked again? (Y/n): ", from)
	line, ok := answer(ctx)
	if !ok {
		return unanswered(ctx)
	}
	if strings.HasPrefix(strings.ToLower(line), "n") {
		return nil
	}
	if pid := inUse(filepath.Join(from, "server.db")); pid != "" {
		return fmt.Errorf("that server is still running (process %s). Stop it with Ctrl+C where it runs, or with: sudo kill %[1]s\nThen run the install again", pid)
	}
	files, _ := filepath.Glob(filepath.Join(from, "server.*")) // the client has one called just "server"
	more, _ := filepath.Glob(filepath.Join(from, "server-*"))
	files = append(files, more...)
	if err := sh(ctx, "mv", append([]string{"-t", svcState, "--"}, files...)...); err != nil {
		return err
	}
	showf("Moved to %s.\n", svcState)
	return nil
}

// install sets the server up as a systemd service running as its own
// unprivileged user, or updates the one that is there. The questions are asked
// the first time, and again if ask is set. A server that is running goes on
// running until all is ready, see update.go.
func install(ctx context.Context, ask bool) error {
	if os.Geteuid() != 0 {
		if ask {
			return errors.New("the server runs as a service here, so its setup must run as root: sudo fresta server setup")
		}
		return errors.New("install must run as root: sudo ./fresta server install")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	_, err = os.Stat(svcUnit)
	update := err == nil
	if sh(ctx, "systemctl", "is-active", "--quiet", applyUnit) == nil {
		return errors.New("another update is being made right now. Try again in a few minutes")
	}
	_ = os.Remove(svcBin + fresh) // from an install that was given up
	bin := svcBin
	if self != svcBin {
		data, err := os.ReadFile(self)
		if err != nil {
			return err
		}
		bin += fresh
		if err := os.WriteFile(bin, data, 0o755); err != nil {
			return err
		}
	}
	if err := sh(ctx, "id", "fresta"); err != nil {
		if err := sh(ctx, "useradd", "--system", "--home-dir", svcState, "--shell", "/usr/sbin/nologin", "fresta"); err != nil {
			return err
		}
	}
	// Root hands the directory over once, when it creates it or finds one that
	// is not the service user's (kept by an uninstall, or copied here). After
	// that its content is written by that user, which root must not trust with
	// another recursive chown.
	err = os.Mkdir(svcState, 0o700)
	if err != nil && !os.IsExist(err) {
		return err
	}
	owner, err := exec.CommandContext(ctx, "stat", "-c", "%U", svcState).Output()
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(owner)) != "fresta" {
		if left, err := os.ReadDir(svcState); err == nil && len(left) == 0 && isTerminal(os.Stdin) {
			if err := adopt(ctx); err != nil {
				return err
			}
		}
		if err := sh(ctx, "chown", "-hR", "fresta:", svcState); err != nil {
			return err
		}
	}
	_ = asService(ctx, "rm", "-f", svcConfig+kept)
	// Everything in the state directory is done as the service user: root never
	// opens files that user controls.
	svc := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "runuser", append([]string{"-u", "fresta", "--", bin, "-dir", svcState}, args...)...)
		// An interrupt reaches it from the terminal too; it gets time to leave.
		cmd.Cancel, cmd.WaitDelay = func() error { return nil }, 5*time.Second
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		cmd.Env = append(os.Environ(), takenEnv(ctx))
		return cmd
	}
	host := ""
	readWays := func() (ready, wanted []string, err error) {
		cmd := svc("ways")
		cmd.Stdout = nil
		out, err := cmd.Output()
		if err != nil {
			return nil, nil, fmt.Errorf("reading the setup: %w", err)
		}
		lines := strings.Split(string(out)+"\n\n", "\n")
		host = strings.TrimSpace(lines[2])
		return strings.Fields(lines[0]), strings.Fields(lines[1]), nil
	}
	ready, wanted, err := readWays()
	if err != nil {
		return err
	}
	switch terminal := isTerminal(os.Stdin); {
	case len(wanted) == 0 && !terminal:
		return errors.New("the first install asks questions: run it in a terminal")
	case ask || terminal && (!update || len(ready) < len(wanted)):
		ask = true
		if update {
			_ = asService(ctx, "cp", "-p", svcConfig, svcConfig+kept) // to go back to, see apply
		}
		if err := svc("setup").Run(); err != nil {
			if update { // the server goes on with the setup it has, so that is what must stay
				_ = asService(context.WithoutCancel(ctx), bin, "-dir", svcState, "undo-setup")
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || ctx.Err() != nil {
				return err
			}
			return errors.New("the setup was not finished. Run the same command again to go on with it") // why, it has said
		}
		if _, wanted, err = readWays(); err != nil {
			return err
		}
	default:
		showf("Clients reach this server by: %s. To change that: sudo fresta server setup\n", namesOf(wanted))
	}
	var ports []string
	share := ""
	if slices.Contains(wanted, core.WayHTTPS) {
		ports = append(ports, `"udp --dport 443" "tcp --dport 443"`)
	}
	if slices.Contains(wanted, core.WayDNS) {
		ports = append(ports, `"udp --dport 53" "tcp --dport 53"`)
		share = unitShare
	}
	text := strings.NewReplacer("PORTS", strings.Join(ports, " "), "SHARE53", share).Replace(unit)
	if err := os.WriteFile(svcUnit+fresh, []byte(text), 0o644); err != nil {
		return err
	}
	if err := startApply(ctx, bin, update && throughTunnel(host)); err != nil {
		return err
	}
	bin = svcBin
	if ask {
		showln("It starts by itself when this machine does.")
		if svc("next").Run() != nil {
			os.Exit(1) // it has said why
		}
		return nil
	}
	show("From now on, \"sudo fresta\" shows a menu with all you can do here.\n\nTesting it...\n\n")
	if svc("check").Run() != nil {
		os.Exit(1) // it has said why
	}
	return nil
}

// uninstall removes what install created. What was set up (the WhatsApp link,
// who may connect) stays for a later install unless the user says otherwise.
func uninstall(ctx context.Context) error {
	if os.Geteuid() != 0 {
		return errors.New("uninstall must run as root: sudo fresta server uninstall")
	}
	if throughTunnel("") && isTerminal(os.Stdin) {
		show("You are connected through this server: without it you lose this connection, and need\nanother way to reach this machine. Go on? (y/N): ")
		if line, _ := answer(ctx); !strings.HasPrefix(strings.ToLower(line), "y") {
			return ctx.Err()
		}
		showln()
	}
	erase := false
	if _, err := os.Stat(svcState); err == nil && isTerminal(os.Stdin) {
		show("This stops and removes the server. Its settings (WhatsApp link, allowed numbers,\naccess codes) can stay on this machine, and the next install uses them again.\nKeep the settings? (Y/n): ")
		line, ok := answer(ctx)
		if !ok {
			return unanswered(ctx)
		}
		erase = strings.HasPrefix(strings.ToLower(line), "n")
	}
	signal.Ignore(syscall.SIGHUP) // the terminal may go with the server
	_ = sh(ctx, "systemctl", "disable", "--now", "fresta")
	for _, path := range []string{svcUnit, svcBin} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if erase {
		if err := os.RemoveAll(svcState); err != nil {
			return err
		}
	} else if _, err := os.Stat(svcState); err == nil {
		// The user is about to go, and its number may be given to another one.
		if err := sh(ctx, "chown", "root:", svcState); err != nil {
			return err
		}
	}
	_ = sh(ctx, "userdel", "fresta")
	_ = sh(ctx, "systemctl", "daemon-reload")
	_ = sh(ctx, "systemctl", "reset-failed", "fresta")
	if !erase {
		showf("Removed. The settings are kept in %[1]s.\n  Use them again:  sudo ./fresta server install\n  Delete them:     sudo rm -r %[1]s\n", svcState)
		return nil
	}
	showln("Removed. To finish: if it was linked to WhatsApp, on the phone: WhatsApp > Linked devices > tap this server > Log out. If it had a domain, delete its two DNS records.")
	return nil
}
