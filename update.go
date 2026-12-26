package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"fresta/core"
)

// How the installed server is replaced. The owner may be working on this machine
// through that very server, so that restarting it ends their connection and
// whatever runs in their terminal. Therefore everything is prepared while the old
// one goes on running; the switch itself is made by a process that does not depend
// on the terminal; and if the new one does not work, the old one is put back.

const (
	applyUnit   = "fresta-update"
	applyResult = "/run/fresta-update" // what came of it, for whoever connects again and asks
	comeBack    = 3 * time.Minute      // for the clients there were, see apply
	fresh, kept = ".new", ".old"
)

var svcConfig = filepath.Join(svcState, "server.json")

// startApply hands the prepared files to apply and waits for what comes of it.
// watch: the person is connected through this server.
func startApply(ctx context.Context, bin string, watch bool) error {
	_ = os.Remove(applyResult)
	args := []string{"--quiet", "--collect", "--unit=" + applyUnit, "--description=Update of the fresta server", bin, "apply"}
	if watch {
		args = append(args, "watch")
		fmt.Print(`
You are connected through this server, so this terminal stops here in a moment. The
rest is done without it. Connect again in a minute and see how it went: sudo fresta
If no device gets back in within 3 minutes, the server returns to what it was before.
`)
	} else {
		fmt.Println("\nStarting it. Should this terminal stop here, connect again and type: sudo fresta")
	}
	if err := sh(ctx, "systemd-run", args...); err != nil {
		return err
	}
	for wait(ctx, 500*time.Millisecond) {
		if text, _ := lastApply(); text != "" {
			fmt.Println(text)
			if !strings.HasPrefix(text, applied) {
				os.Exit(1) // it has said why
			}
			return nil
		}
		// It is gone when it has written that down, or for another reason, and then will not.
		if sh(ctx, "systemctl", "is-active", "--quiet", applyUnit) != nil && ctx.Err() == nil {
			if text, _ := lastApply(); text == "" {
				return errors.New("the update ended without saying how it went. See why with: sudo journalctl -u " + applyUnit + " -n 30\nIs the server running? sudo fresta")
			}
		}
	}
	return ctx.Err()
}

const applied = "✅"

// lastApply returns what came of the last update since this machine started.
func lastApply() (text string, when time.Time) {
	b, err := os.ReadFile(applyResult)
	if err != nil {
		return "", when
	}
	if fi, err := os.Stat(applyResult); err == nil {
		when = fi.ModTime()
	}
	return strings.TrimSpace(string(b)), when
}

// apply makes the switch: it runs as a service of its own.
func apply(ctx context.Context, watch bool) error {
	if os.Geteuid() != 0 {
		return errors.New("this is a part of: sudo ./fresta server install")
	}
	// Stopped halfway, by a shutdown for one, it still puts the old one back.
	done := make(chan struct{})
	defer close(done)
	lastResort = func() {
		select {
		case <-done:
		case <-time.After(time.Minute):
		}
	}
	before, err := readDevices()
	if err == nil && !slices.ContainsFunc(before, func(c core.ClientInfo) bool { return c.Connected }) {
		watch = false // nobody was connected, so nobody comes back
	}
	held := portsHeld(ctx)
	files := []string{svcBin, svcUnit}
	had := true // a server that can be put back
	for _, f := range files {
		_ = os.Remove(f + kept)
		if os.Link(f, f+kept) != nil {
			had = false
		}
	}
	problem := func() error {
		for _, f := range files {
			if err := os.Rename(f+fresh, f); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if err := restart(ctx); err != nil {
			return err
		}
		unit, _ := os.ReadFile(svcUnit)
		held = slices.DeleteFunc(held, func(port string) bool { // a way that was turned off
			return !strings.Contains(string(unit), strings.Replace(port, " ", " --dport ", 1))
		})
		if err := healthy(ctx, held); err != nil {
			return err
		}
		if watch {
			return returned(ctx)
		}
		return nil
	}()
	ctx = context.WithoutCancel(ctx)
	text := applied + " The server runs version " + version + "."
	switch {
	case problem == nil:
		_ = asService(ctx, "rm", "-f", svcConfig+kept)
	case !had:
		text = "❌ The service was installed but does not work: " + problem.Error() + "\n   See why with: sudo journalctl -u fresta -n 30"
	default:
		text = "↩️  The change was undone, and the server is as it was before: " + problem.Error() + "\n   What it said: sudo journalctl -u fresta -n 50"
		_ = asService(ctx, svcBin, "-dir", svcState, "undo-setup") // still the new one
		for _, f := range files {
			_ = os.Rename(f+kept, f)
		}
		if err := restart(ctx); err != nil {
			text = "❌ The change did not work (" + problem.Error() + "), and neither did going back: " + err.Error()
		}
	}
	for _, f := range files {
		_ = os.Remove(f + kept)
	}
	fmt.Println(text)
	if err := os.WriteFile(applyResult+fresh, []byte(text+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(applyResult+fresh, applyResult)
}

// undoSetup puts back what a setup changes, from the copy of the configuration made before
// it; there is none if it was not changed. All else stays as it is now: the server has gone
// on, and devices may have joined or been removed.
func undoSetup(path string) error {
	if _, err := os.Stat(path + kept); err != nil {
		return nil
	}
	old, err := core.LoadServerConfig(path + kept)
	if err != nil {
		return err
	}
	if err := core.EditServerConfig(path, func(c *core.ServerConfig) error {
		c.Ways = old.Ways
		if old.DNS == nil || c.DNS == nil {
			c.DNS = old.DNS
		} else {
			c.DNS.Domain, c.DNS.IP = old.DNS.Domain, old.DNS.IP
		}
		return nil
	}); err != nil {
		return err
	}
	return os.Remove(path + kept)
}

func restart(ctx context.Context) error {
	for _, args := range [][]string{{"daemon-reload"}, {"reset-failed", "fresta"}, {"enable", "fresta"}, {"restart", "fresta"}} {
		if err := sh(ctx, "systemctl", args...); err != nil && args[0] != "reset-failed" {
			return err
		}
	}
	return nil
}

// asService runs a command as the service's user: root never touches what that
// user controls.
func asService(ctx context.Context, args ...string) error {
	return sh(ctx, "runuser", append([]string{"-u", "fresta", "--"}, args...)...)
}

// healthy waits until the restarted server runs, tells who is connected, and has
// the ports the one before it had; and sees whether it stays so.
func healthy(ctx context.Context, held []string) error {
	problem := errors.New("")
	look := func() bool {
		_, err := readDevices()
		have := portsHeld(ctx)
		missing := slices.DeleteFunc(slices.Clone(held), func(p string) bool { return slices.Contains(have, p) })
		switch {
		case sh(ctx, "systemctl", "is-active", "--quiet", "fresta") != nil:
			problem = errors.New("it does not keep running")
		case err != nil:
			problem = errors.New("it does not get going")
		case len(missing) > 0:
			problem = errors.New("it did not get the port " + strings.Join(missing, " and "))
		default:
			return true
		}
		return false
	}
	good := 0
	for range 90 { // where there is only WhatsApp, reaching that comes first, and can take a while
		if good++; !look() {
			good = 0
		}
		if good == 6 { // one that fails right after its start has failed by now
			return nil
		}
		// systemd starts one that ends again, every few seconds.
		out, _ := exec.CommandContext(ctx, "systemctl", "show", "-P", "NRestarts", "fresta").Output()
		if n, _ := strconv.Atoi(strings.TrimSpace(string(out))); n >= 2 {
			return errors.New("it does not keep running")
		}
		if !wait(ctx, time.Second) {
			return ctx.Err()
		}
	}
	return problem
}

// returned waits until a client is connected again. Which one says nothing: the new
// version may call it by another name.
func returned(ctx context.Context) error {
	for end := time.Now().Add(comeBack); time.Now().Before(end); {
		now, _ := readDevices()
		if slices.ContainsFunc(now, func(c core.ClientInfo) bool { return c.Connected }) {
			return nil
		}
		if !wait(ctx, time.Second) {
			return ctx.Err()
		}
	}
	return errors.New("nobody who was connected got back in. If the change was meant to do that, make it over another connection, not through this server")
}

// portsHeld returns the ports the server has now.
func portsHeld(ctx context.Context) (ports []string) {
	for _, p := range []string{"tcp 443", "udp 443", "udp 53"} {
		proto, port, _ := strings.Cut(p, " ")
		out, _ := exec.CommandContext(ctx, "ss", "-Hlnp", "--"+proto, "sport = :"+port).Output()
		if strings.Contains(string(out), `(("fresta",`) {
			ports = append(ports, p)
		}
	}
	return ports
}

// throughTunnel reports whether the person at this terminal is connected through
// the server on this machine: their SSH connection then comes from the machine
// itself. host is its address on the internet.
func throughTunnel(host string) bool {
	for pid := "self"; pid != "" && pid != "0" && pid != "1"; pid = parentOf(pid) {
		env, _ := os.ReadFile("/proc/" + pid + "/environ") // sudo leaves the variable out, its parent has it
		for v := range strings.SplitSeq(string(env), "\x00") {
			if ssh, ok := strings.CutPrefix(v, "SSH_CONNECTION="); ok {
				return fromHere(ssh, host)
			}
		}
	}
	return false
}

func parentOf(pid string) string {
	b, _ := os.ReadFile("/proc/" + pid + "/status")
	_, after, _ := strings.Cut(string(b), "\nPPid:")
	line, _, _ := strings.Cut(after, "\n")
	return strings.TrimSpace(line)
}

// fromHere reads sshd's "client-address port server-address port".
func fromHere(ssh, host string) bool {
	f := strings.Fields(ssh)
	if len(f) != 4 {
		return false
	}
	if f[0] == f[2] || f[0] == host {
		return true
	}
	addrs, _ := net.InterfaceAddrs()
	return slices.ContainsFunc(addrs, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		return ok && n.IP.Equal(net.ParseIP(f[0]))
	})
}
