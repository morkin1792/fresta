package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"fresta/core"
)

const generalHelp = `Internet on networks that only let WhatsApp or DNS through.

Run it without a command to choose from a menu, or:

On the server:
  sudo ./fresta server install    set it up, or update it
  sudo fresta server clients      add and remove clients: your devices, other people
  sudo fresta server devices      see who is connected
  sudo fresta server check        test it, and see how to fix what is wrong
  sudo fresta server setup        change how clients reach it
  sudo fresta server uninstall    remove it

On your computer:
  sudo ./fresta client connect    connect
  ./fresta client login           change how it gets in: access code, WhatsApp, or both
  ./fresta client manage          add and remove the server's clients, if you are an admin

Less used: server next, server run.
"server" and "client" can be left out: "fresta connect" is enough.
About one command, with its options:  ./fresta help connect
`

// commandHelp is what "help COMMAND" shows: which part of the program the command belongs
// to, a text, and the options that belong to it, under headings.
var commandHelp = map[string]struct {
	side, text string
	flags      []string
}{
	"install": {"server", `sudo ./fresta server install

Sets this machine up as the server: asks how clients should reach it, keeps it
running as a service, and goes with you through what is left to do. Run a newer
version's install to update; the settings stay.
`, nil},
	"setup": {"server", `sudo fresta server setup

Asks again how clients should reach the server: by HTTPS, WhatsApp or DNS, or by
several of them. Also changes the domain and the address.
`, nil},
	"next": {"server", `sudo fresta server next

Goes through what is left to do after the setup: the hosting company's firewall,
the DNS records, and connecting a phone or computer.
`, nil},
	"check": {"server", `sudo fresta server check

Tests every way into the server and says how to fix what does not work.
`, nil},
	"devices": {"server", `sudo fresta server devices

Shows who is connected to the server, by which way, and how much they use.
`, nil},
	"clients": {"server", `sudo fresta server clients                see the clients, add, change and remove them
sudo fresta server clients add NAME       let somebody in with an access code
sudo fresta server clients code NAME      a code for their next device
sudo fresta server clients add +NUMBER    let somebody in with their own WhatsApp number
sudo fresta server clients number NAME +NUMBER    let a client that has a name use WhatsApp too
sudo fresta server clients remove NAME    cut a client off, or take a number away
sudo fresta server clients admin NAME     make them an admin ("off" at the end undoes it)
sudo fresta server clients end NAME       end a code from before version 0.1.35

A client is who may connect: a name or a WhatsApp number. An access code works once and
for 5 minutes, or for 24 hours with "24h" at the end. The device that uses it has access from
then on, in place of the client's device before it. A WhatsApp number can have 3 devices.
An admin also reaches the server itself, for SSH, and can add and remove clients from
anywhere: in the app's Settings, on a Linux computer with ./fresta client manage, or by
WhatsApp message (/help lists the commands).
`, nil},
	"uninstall": {"server", `sudo fresta server uninstall

Removes the server from this machine. It can keep the settings for later.
`, nil},
	"run": {"server", `./fresta server run

Runs the server in this terminal, until you close it, instead of as a service.
HTTPS and DNS need root for their ports: sudo ./fresta server run
`, []string{"Rarely needed", "dns-listen", "dir", "debug", "cc"}},
	"connect": {"client", `sudo ./fresta client connect           sends this whole computer through the server
./fresta client connect -socks 1080    only the programs you set to use this proxy;
                                       needs no root

Connects this computer to your server, by the fastest way that works. The first
time it asks for an access code, or to link WhatsApp. Try a proxy with:

  curl -x socks5h://127.0.0.1:1080 https://ifconfig.me

For the whole computer and a proxy too, add -vpn. On macOS and Windows there is
only the proxy.

WhatsApp does not allow this kind of use and may ban the number: prefer one you
can afford to lose.
`, []string{"Options", "socks", "http", "vpn", "code", "mode", "server", "replace", "call-only", "Rarely needed", "dns-resolver", "dns-direct", "dir", "debug", "cc"}},
	"login": {"client", `./fresta client login

Shows and changes how this computer gets to its server: with an access code, with
WhatsApp, or with both, which works in more places.

./fresta client login whatsapp             links WhatsApp, without the question
./fresta client login -code ACCESS-CODE    uses an access code, which works once
`, nil},
	"manage": {"client", `./fresta client manage                your devices; for admins, the server's clients
./fresta client manage move           a code to move your access to another device

For the server's admins, the same as "server clients" there:

./fresta client manage add NAME       let somebody in with an access code
./fresta client manage code NAME      a code for their next device
./fresta client manage add +NUMBER    let somebody in with their own WhatsApp number
./fresta client manage remove NAME    cut a client off

A computer linked to
WhatsApp can also send the server any of its commands, such as:

./fresta client manage status         all of them: ./fresta client manage help
`, []string{"Options", "server"}},
}

// usage prints the help for the command that words end with, or for the program.
func usage(words []string) {
	help := func(format string, a ...any) {
		fmt.Fprint(os.Stderr, paint(errColors, "", fmt.Sprintf(format, a...)))
	}
	help("🌿 fresta %s\n\n", version)
	command := ""
	for _, w := range words { // "connect" and "client connect" alike
		if _, ok := commandHelp[w]; ok {
			command = w
			break
		}
	}
	h, ok := commandHelp[command]
	if !ok {
		help("%s", generalHelp)
		return
	}
	help("%s", h.text)
	for _, name := range h.flags {
		f := flag.Lookup(name)
		if f == nil {
			help("\n%s:\n", name)
			continue
		}
		value, text := flag.UnquoteUsage(f)
		help("  %-22s %s\n", "-"+name+" "+value, text)
	}
}

// choice is a line of the menu: a command of this program.
type choice struct {
	text string
	root bool
	args []string
}

func choices() []choice {
	if side == "server" && !serviceInstalled() {
		var list []choice
		if runtime.GOOS == "linux" {
			list = append(list, choice{"🏠 Make this machine the server", true, []string{"server", "install"}})
		}
		return append(list, choice{"🖥️  Run the server in this terminal only", false, []string{"server", "run"}})
	}
	if side != "client" && serviceInstalled() {
		list := []choice{
			{"👥 Clients: connect a device, add or remove people", true, []string{"server", "clients"}},
			{"📊 See who is connected", true, []string{"server", "devices"}},
			{"🔍 Test the server, and see how to fix it", true, []string{"server", "check"}},
			{"🔧 Change the setup: HTTPS, WhatsApp, DNS, domain", true, []string{"server", "setup"}},
			{"❌ Uninstall", true, []string{"server", "uninstall"}},
		}
		if self, err := os.Executable(); err == nil && self != svcBin {
			list = append([]choice{{"✨ Update the server to this version (" + version + ")", true, []string{"server", "install"}}}, list...)
		}
		return list
	}
	var list []choice
	if runtime.GOOS == "linux" {
		list = append(list, choice{"🚀 Connect this whole computer", true, []string{"client", "connect"}})
	}
	list = append(list, choice{"🧩 Connect only some programs (by a SOCKS5 proxy)", false, []string{"client", "connect", "-socks", "1080"}})
	_, err := os.Stat(filepath.Join(*dir, "dns"))
	if err == nil || core.Linked(filepath.Join(*dir, "client.db")) { // else connecting asks for one of them
		list = append(list, choice{"🔑 How this computer gets in: access code, WhatsApp", false, []string{"client", "login"}})
		text := "📱 Your devices: move to another, or cut one off"
		if _, err := os.Stat(adminNote()); err == nil {
			text = "👥 Clients: add or remove people"
		}
		list = append(list, choice{text, false, []string{"client", "manage"}})
	}
	if side == "client" {
		return list
	}
	if runtime.GOOS == "linux" {
		return append(list, choice{"🏠 Make this machine the server", true, []string{"server", "install"}})
	}
	return append(list, choice{"🏠 Run the server in this terminal", false, []string{"server", "run"}})
}

func serviceInstalled() bool {
	_, err := os.Stat(svcUnit)
	return err == nil && *dir == defaultDir()
}

// whatsAppGone reports whether the service is to be reached by WhatsApp, which has
// removed it from the linked devices. Only root can find out.
func whatsAppGone(ctx context.Context) bool {
	if os.Geteuid() != 0 {
		return false
	}
	out, _ := exec.CommandContext(ctx, "runuser", "-u", "fresta", "--", svcBin, "-dir", svcState, "ways").Output()
	lines := strings.Split(string(out)+"\n\n", "\n")
	return strings.Contains(lines[1], core.WayWhatsApp) && !strings.Contains(lines[0], core.WayWhatsApp)
}

// menu offers the commands to who does not want to know them. Each runs as a
// process of its own, as if it had been typed.
func menu(ctx context.Context) error {
	for {
		showf("\n🌿 fresta %s", version)
		if side != "client" && serviceInstalled() {
			state := "✅ the server is running"
			if sh(ctx, "systemctl", "is-active", "--quiet", "fresta") != nil {
				state = "❌ the server is NOT running (see why: sudo journalctl -u fresta -n 30)"
			}
			showf("\n   %s", state)
			if whatsAppGone(ctx) {
				show("\n   ❌ WhatsApp is not linked any more, so nobody gets in that way. To link it again,\n      change the setup: Enter keeps the rest, and it shows the code to scan")
			}
			if text, when := lastApply(); text != "" && time.Since(when) < 24*time.Hour {
				showf("\n   Last update, at %s: %s", when.Format("15:04"), text)
			}
		}
		show("\n\n")
		list := choices()
		for i, c := range list {
			showf("  %d) %s\n", i+1, c.text)
		}
		show("\nType a number, or press Enter to leave: ")
		line, ok := answer(ctx)
		if !ok || line == "" {
			return ctx.Err()
		}
		n, err := strconv.Atoi(line)
		if err != nil || n < 1 || n > len(list) {
			continue
		}
		c := list[n-1]
		self, err := os.Executable()
		if err != nil {
			return err
		}
		args := append([]string{self, "-dir", *dir}, c.args...)
		if *dir == defaultDir() {
			args = append([]string{self}, c.args...) // root has a default of its own
		}
		if c.root && os.Geteuid() != 0 {
			args = append([]string{"sudo"}, args...)
		}
		showln()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		var exit *exec.ExitError
		if err := cmd.Run(); err != nil && !errors.As(err, &exit) { // else it has said why itself
			return err
		}
		if ctx.Err() != nil { // Ctrl+C reached this process too
			return ctx.Err()
		}
	}
}
