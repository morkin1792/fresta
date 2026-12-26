package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fresta/core"
)

// The command-line side of access codes, which clients come in with by HTTPS and
// DNS: setting the server up for them, handing them out, and checking that
// clients can get in.

var (
	accessCode  = flag.String("code", "", "the server's access `code` (remembered)")
	dnsResolver = flag.String("dns-resolver", "", "DNS `servers` to go through (normally found by itself)")
	dnsDirect   = flag.String("dns-direct", "", "the server's own `address`, if it is not the one its access code gives")
	replace     = flag.String("replace", "", "take the place of this `device`, if there is no other")
	dnsListen   = flag.String("dns-listen", "", "UDP `addresses` for DNS (normally port 53 of this machine)")
)

func dnsListenAddrs() []string {
	if *dnsListen != "" {
		return strings.Split(*dnsListen, ",")
	}
	return core.DNSListenAddrs()
}

// viaService runs this same command as the service's user when root runs it on
// a machine with the service installed, so that root never writes into a
// directory another user controls. It reports whether it did.
func viaService(ctx context.Context, args ...string) (bool, error) {
	if _, err := os.Stat(svcUnit); err != nil || *dir != defaultDir() {
		return false, nil
	}
	if os.Geteuid() != 0 {
		// Without this a user would be shown, and would change, a setup of
		// their own that the running service knows nothing about.
		return true, fmt.Errorf("this machine runs the server as a service, so its settings need root: sudo fresta server %s", strings.Join(args, " "))
	}
	if args[0] == "check" || args[0] == "next" {
		// The other program may have started, or put its rule first, only now.
		if unit, _ := os.ReadFile(svcUnit); strings.Contains(string(unit), unitShare) && sharePort53(ctx) {
			fmt.Print("  🔧 WireGuard was taking UDP port 53 for itself. Solved: now both use it.\n     (A test right now can still fail; then test again in a minute.)\n\n")
		}
	}
	cmd := exec.CommandContext(ctx, "runuser", append([]string{"-u", "fresta", "--", svcBin, "-dir", svcState}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), takenEnv(ctx)) // only root can find it out
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.ExitCode()) // it has said why itself
	}
	return true, err
}

// wp is how the user calls the server's commands for the setup in use: with sudo when
// that is the installed service's.
func wp() string {
	switch *dir {
	case svcState:
		return "sudo fresta server"
	case defaultDir():
		return "./fresta server"
	}
	return "./fresta -dir " + *dir + " server"
}

// check tests every way in that this machine can test.
func check(ctx context.Context) error {
	if done, err := viaService(ctx, "check"); done {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ways := offered(cfg)
	if len(ways) == 0 {
		return fmt.Errorf("this server is not set up yet. Set it up with: %s setup", wp())
	}
	if *dir == svcState && sh(ctx, "systemctl", "is-active", "--quiet", "fresta") != nil {
		return errors.New("the service is not running. Start it with: sudo systemctl restart fresta\nIf it stops again, see why with: sudo journalctl -u fresta -n 30")
	}
	ok := true
	if slices.Contains(ways, core.WayWhatsApp) {
		if core.Linked(filepath.Join(*dir, "server.db")) {
			fmt.Println("  ✅ WhatsApp: linked. It needs no open ports.")
		} else {
			ok = false
			fmt.Printf("  ❌ WhatsApp: not linked (any more). Link it with: %s setup\n", wp())
		}
	}
	codes := cfg.Offers(core.WayHTTPS) || cfg.Offers(core.WayDNS)
	if codes {
		good, report, badRecords := cfg.CheckDNS(ctx, taken(ctx))
		printReport(report)
		if badRecords {
			fmt.Print("\n" + dnsRecords(cfg.DNS))
		}
		ok = ok && good
	}
	if !ok {
		return fmt.Errorf("not everything works yet. When that is solved, test again: %s check", wp())
	}
	fmt.Println("\n🎉 All good on this machine.")
	if cfg.Offers(core.WayHTTPS) {
		fmt.Println("If clients still cannot connect by HTTPS, the hosting company's firewall is\nclosed: open TCP 443 and UDP 443 in its control panel.")
	}
	return nil
}

// nextSteps says what is left for the owner to do after a setup. With the service
// running and a person at the terminal it goes through it with them, one step at
// a time.
func nextSteps(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	https, dns := cfg.Offers(core.WayHTTPS), cfg.Offers(core.WayDNS)
	together := *dir == svcState && isTerminal(os.Stdin)
	type step struct {
		title, text string
		after       func() error // if together
	}
	var steps []step
	enter := func(prompt string) (string, error) {
		fmt.Print(prompt)
		line, ok := answer(ctx)
		if !ok {
			fmt.Println()
			return "", unanswered(ctx)
		}
		return line, nil
	}

	if https || dns {
		ports := []string{}
		if https {
			ports = append(ports, "TCP 443", "UDP 443")
		}
		if dns {
			ports = append(ports, "UDP 53")
		}
		text := fmt.Sprintf("If your hosting company has one (also called security group), open in its\ncontrol panel, for incoming traffic from anywhere:\n\n    %s\n", strings.Join(ports, ", "))
		if *dir == svcState {
			text += "\nThe firewall of this machine itself is taken care of.\n"
		} else {
			text += "\nThe same goes for a firewall on this machine.\n"
		}
		steps = append(steps, step{"The hosting company's firewall", text, func() error {
			_, err := enter("Press Enter when it is open, or if there is none: ")
			return err
		}})
	}

	dnsWorks := true
	if dns && cfg.DNS.Domain != "" {
		if together {
			fmt.Println("\nLooking at what works already...")
			dnsWorks, _, _ = cfg.CheckDNS(ctx, taken(ctx))
		}
		if !together || !dnsWorks {
			steps = append(steps, step{"Two DNS records, which create " + cfg.DNS.Domain, dnsRecords(cfg.DNS), func() error {
				prompt := "Press Enter when you have added them, and they get tested (s skips this): "
				for {
					line, err := enter(prompt)
					if err != nil || strings.HasPrefix(strings.ToLower(line), "s") {
						return err
					}
					fmt.Print("Testing...\n\n")
					var report []string
					dnsWorks, report, _ = cfg.CheckDNS(ctx, taken(ctx))
					printReport(report)
					if dnsWorks {
						return nil
					}
					prompt = "\nPress Enter to test again (s skips this, to finish later): "
				}
			}})
		}
	}

	if *dir != svcState { // the server is not running yet
		if command != "run" {
			steps = append(steps, step{"Start it", fmt.Sprintf("    %s run\n\nAnd test it from another terminal:\n\n    %[1]s check\n", wp()), nil})
		}
	}

	name := "" // not somebody else's: who uses the code takes their place
	if slices.Contains(userNames(cfg), firstName) {
		name = firstName
	}
	const connect = "Connect a phone or computer"
	steps = append(steps, step{connect, "", nil}) // its code is made when it is shown: it does not last long
	code := ""

	fmt.Printf("\nClients will reach this server by: %s.\n", namesOf(offered(cfg)))
	for i, s := range steps {
		if s.title == connect {
			if s.text, code, err = howToConnect(name); err != nil {
				return err
			}
		}
		fmt.Printf("\n--- Step %d of %d: %s ---\n\n%s", i+1, len(steps), s.title, s.text)
		if together && s.after != nil {
			fmt.Println()
			if err := s.after(); err != nil {
				return err
			}
		}
	}
	if code != "" {
		showQR(code)
	}
	if !together {
		return nil
	}
	fmt.Println("\nFor everything else, such as adding other clients, there is a menu: sudo fresta")
	if !dnsWorks {
		fmt.Printf("DNS does not work yet. To go on with it: %s next\n", wp())
		return nil
	}
	fmt.Print("\n--- A last test ---\n\n")
	return check(ctx)
}

// howToConnect says how the person called name connects a device: with an access code, if
// the server uses them and there is no device yet.
func howToConnect(name string) (text, code string, err error) {
	cfg, err := loadConfig()
	if err != nil {
		return "", "", err
	}
	if cfg.Offers(core.WayHTTPS) || cfg.Offers(core.WayDNS) {
		if name != "" && cfg.Devices(name) == 0 && cfg.DNS.Users[name] == "" {
			left := time.Duration(0)
			if err := core.EditServerConfig(configPath(), func(c *core.ServerConfig) error {
				code, left = c.NewCode(name)
				return nil
			}); err != nil {
				return "", "", err
			}
			text = fmt.Sprintf("With this access code:\n\n    %s\n\n%s\nToo late? For another code: %s clients code %s\n", code, codeHelp(code, left), wp(), name)
		} else {
			text = fmt.Sprintf("Add a client, who gets an access code:  %s clients add NAME\n", wp())
		}
	}
	if cfg.Offers(core.WayWhatsApp) {
		if text != "" {
			text += "\n"
		}
		text += `With WhatsApp, linked to the same number as this server:

    Android:  the app > "With WhatsApp" (already set up? Settings)
    Linux:    sudo ./fresta client connect

To let other WhatsApp numbers in, add them as clients.
`
	}
	return text, code, nil
}

// printReport prints the findings of CheckDNS in lines of a readable length.
func printReport(report []string) {
	const indent = "     " // as wide as the mark in front
	for _, line := range report {
		for len(line) > 80 {
			cut := strings.LastIndex(line[:81], " ")
			if cut <= len(indent) {
				break
			}
			fmt.Println(line[:cut])
			line = indent + line[cut+1:]
		}
		fmt.Println(line)
	}
}

// firstName is who gets the access code that the setup makes: the owner.
const firstName = "owner"

// userNames returns the people with an access code.
func userNames(cfg *core.ServerConfig) []string {
	if cfg.DNS == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(cfg.DNS.Users))
}

// codeHelp says how a person connects with their access code, ready to copy.
func codeHelp(code string, left time.Duration) string {
	return fmt.Sprintf(`    Linux:    sudo ./fresta client connect -code %s
    Android:  open the app > "With an access code", then scan the code below or
              paste the text (already set up? Settings > Access code)

It works once, on one device, and only for the next %s.
`, code, spanText(left))
}

// spanText is a time in words, no longer than it is.
func spanText(d time.Duration) string {
	switch m := int(d.Minutes()); {
	case m >= 120:
		return fmt.Sprintf("%d hours", int((d + time.Minute).Hours()))
	case m >= 2:
		return fmt.Sprintf("%d minutes", int((d + 10*time.Second).Minutes()))
	}
	return fmt.Sprintf("%d seconds", int(d.Seconds()))
}

// dnsRecords explains the two DNS records the owner has to create.
func dnsRecords(d *core.DNSConfig) string {
	parent := d.Registered()
	name := func(full string) string { return strings.TrimSuffix(full, "."+parent) }
	return fmt.Sprintf(`Open the DNS settings of %[1]s, at the company you bought it from (or at
Cloudflare, if it manages the domain). It should have these two records:

    Type   Name        Value
    A      %-11[2]s %[3]s
    NS     %-11[4]s %[5]s

  - If the panel wants full names: %[5]s and %[6]s.
  - Cloudflare: set the A record to "DNS only" (grey cloud, not orange).
  - Leave TTL and everything else as offered.
`, parent, name(d.NSName()), d.IP, name(d.Domain), d.NSName(), d.Domain)
}

// codesSetup asks for what access codes need and saves it: the server's
// address, and for the DNS way a domain. What is set already is offered as the
// default.
func codesSetup(ctx context.Context, old *core.DNSConfig, dns bool) error {
	if old == nil {
		old = &core.DNSConfig{}
	}
	domain, ip := "", old.IP
	if dns {
		domain = old.Domain
		fmt.Print(`
A subdomain, for DNS

DNS needs a new subdomain of a domain you own. You only choose its name now: the
end of this setup shows the two DNS records that create it, ready to copy.

  - One letter is best. If you own example.com, type t.example.com. The whole name
    is sent with every bit of data, so a shorter one uploads a little faster. If
    you own several domains, use the shortest.
  - Choose a name you do not use yet. The rest of the domain, such as its website
    and email, is not affected.

No domain? Go on without. DNS then only helps on the few networks that let port 53
straight through.

`)
	}
	for dns {
		if domain == "" {
			fmt.Print("Subdomain, like t.example.com (Enter to go on without): ")
		} else {
			fmt.Print("Subdomain (Enter for " + domain + ", - to go on without): ")
		}
		line, ok := answer(ctx)
		if !ok {
			return unanswered(ctx)
		}
		if line != "" {
			domain = strings.TrimPrefix(line, "-")
		}
		if domain == "" {
			break
		}
		if err := new(core.ServerConfig).SetupDNS(domain, ""); err != nil {
			if sub := subdomainOf(domain); sub != "" {
				fmt.Printf("%s is the whole domain: its website and email would stop working. A subdomain\nof it, like %s, leaves them alone.\n", domain, sub)
				domain = sub
				continue
			}
			fmt.Println(err)
			domain = old.Domain
			continue
		}
		break
	}
	fmt.Println("\nThis server's address on the internet")
	if ip == "" {
		ip = core.PublicIP(ctx)
	}
	for {
		fmt.Print("Public IPv4 address" + orDefault(ip) + ": ")
		line, ok := answer(ctx)
		if !ok {
			return unanswered(ctx)
		}
		if line != "" {
			ip = line
		}
		if err := new(core.ServerConfig).SetupDNS(domain, ip); err != nil || ip == "" {
			fmt.Println("That is not an IPv4 address like 203.0.113.7.")
			ip = old.IP
			continue
		}
		break
	}
	return core.EditServerConfig(configPath(), func(cfg *core.ServerConfig) error {
		if err := cfg.SetupDNS(domain, ip); err != nil {
			return err
		}
		if addr, err := netip.ParseAddr(ip); err == nil && (addr.IsPrivate() || addr.IsLoopback()) {
			fmt.Printf("\nNote: %s is a private address, which the internet cannot reach. If this server\nhas a public address in front of it (many clouds do), that is the one to give.\n", ip)
		}
		switch before := old.Host(); {
		case len(cfg.DNS.Users) == 0:
			if err := cfg.AddDNSUser(firstName); err != nil {
				return err
			}
			cfg.SetAdmin(firstName, true)
		case before == cfg.DNS.Host():
		case before == ip:
			fmt.Printf("\nDevices now need the domain to connect by DNS. Those that have access go on, but\nonly by HTTPS. For DNS too, give each a new code: %s clients\n", wp())
		default:
			fmt.Printf("\nThe server's name changed, so devices do not find it any more. Give each a new\ncode: %s clients\n", wp())
		}
		return nil
	})
}

// subdomainOf suggests a subdomain for the tunnel to who typed a whole domain, or
// returns "" if that is not what they typed.
func subdomainOf(domain string) string {
	c := new(core.ServerConfig)
	if c.SetupDNS("t."+domain, "") != nil {
		return ""
	}
	return c.DNS.Domain
}

// showQR draws an access code for the app to scan.
func showQR(code string) {
	if isTerminal(os.Stdout) {
		fmt.Println()
		drawQR(code)
	}
}

func orDefault(v string) string {
	if v == "" {
		return ""
	}
	return " (Enter keeps " + v + ")"
}

// rememberCode saves the access code when it is given on the command line, and
// recalls it when it is not.
func rememberCode() error {
	saved := *dir + "/dns"
	if *accessCode != "" {
		code := core.FindDNSCode(*accessCode) // also in the whole message it came in
		if code == "" {
			return core.CheckDNSCode(*accessCode)
		}
		*accessCode = code
		if err := os.MkdirAll(*dir, 0o700); err != nil {
			return err
		}
		if b, err := os.ReadFile(saved); err == nil && core.IsOnceCode(code) && !core.IsOnceCode(string(b)) {
			if err := os.WriteFile(codeBefore(), b, 0o600); err != nil {
				return err
			}
		}
		return os.WriteFile(saved, []byte(code+"\n"), 0o600)
	}
	if b, err := os.ReadFile(saved); err == nil {
		*accessCode = strings.TrimSpace(string(b))
	}
	return nil
}

// codeBefore keeps what was saved before a code that works once, in case that one is of no use.
func codeBefore() string { return *dir + "/dns-before" }

// joiningFile is core.Client.Joining.
func joiningFile() string { return *dir + "/joining" }

// dropCode goes back to that.
func dropCode() {
	*accessCode = codeBeforeText()
	if os.Rename(codeBefore(), *dir+"/dns") != nil {
		_ = os.Remove(*dir + "/dns")
	}
}

// This device's own key is kept in a second file too. So it can be told from a code that the
// user chose, or has taken away, which the server does not replace.
func givenCode() string { return *dir + "/dns-given" }

func takesCode() bool {
	given, _ := os.ReadFile(givenCode())
	code := *accessCode
	if core.IsOnceCode(code) {
		code = codeBeforeText() // what counts again if that one is not taken
	}
	return strings.TrimSpace(string(given)) == code
}

func codeBeforeText() string {
	b, _ := os.ReadFile(codeBefore())
	return strings.TrimSpace(string(b))
}

func keepCode(code string) error {
	*accessCode = code
	_ = os.Remove(codeBefore())
	if err := os.WriteFile(givenCode(), []byte(code+"\n"), 0o600); err != nil {
		return err
	}
	return os.WriteFile(*dir+"/dns", []byte(code+"\n"), 0o600)
}

// dnsLevelText says in plain words how the client got through.
func dnsLevelText(level string) string {
	switch level {
	case core.LevelDirect:
		return "straight to the server: the fast way"
	case core.LevelTCP:
		return "straight to the server over TCP: fast"
	case core.LevelPort53:
		return "straight to the server on port 53: fast"
	case core.LevelDirectDNS:
		return "by DNS queries straight to the server"
	case core.LevelResolver:
		return "through this network's DNS resolver: expect a slow line"
	case core.LevelSmall:
		return "through this network's DNS resolver, which only passes small answers: expect a very slow line"
	}
	return level
}
