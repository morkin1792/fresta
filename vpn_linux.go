package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"fresta/core"
)

// VPN mode routes the whole machine into the tunnel, the way wg-quick does:
//
//   - a TUN interface takes the default route, in a routing table of its own;
//   - a rule sends every packet there except those carrying our mark, which are
//     the tunnel's own connections to WhatsApp and take the ordinary route;
//   - a rule ahead of it keeps local networks (anything in the main table more
//     specific than the default route) reachable directly.
//
// The interface exists only while this process holds it open, and its routes go
// with it, so a crash cannot leave the machine routing into nothing. The rules
// and the IPv6 refusal do stay behind after a crash; the next run removes them.
const (
	vpnDev   = "fresta"
	vpnMark  = 0x7770
	vpnTable = "7770"
	vpnPref  = "7770" // the rule into the VPN table
	lanPref  = "7769" // the rule that keeps local networks direct
)

// vpnUp creates the interface, starts serving it and installs the routing.
func vpnUp(ctx context.Context, c *core.Client) (down func(), err error) {
	if _, err := net.InterfaceByName(vpnDev); err == nil { // it lives as long as the program that made it
		return nil, errors.New("this computer is connected already, by another fresta that is running")
	}
	vpnRules("del") // left over from a run that was killed
	fd, err := openTUN(vpnDev)
	if err != nil {
		return nil, err
	}
	stop, err := c.ServeTUN(fd, 1500) // owns fd from here
	if err != nil {
		return nil, err
	}
	down = func() {
		vpnRules("del")
		stop()
	}
	mark := fmt.Sprintf("%#x", vpnMark)
	for _, cmd := range [][]string{
		{"ip", "addr", "add", "10.66.0.2/32", "dev", vpnDev},
		{"ip", "link", "set", "dev", vpnDev, "up", "mtu", "1500"},
		{"ip", "route", "add", "default", "dev", vpnDev, "table", vpnTable},
		// Replies to marked packets must pass reverse-path filtering.
		{"sysctl", "-q", "-w", "net.ipv4.conf.all.src_valid_mark=1"},
		{"ip", "rule", "add", "not", "fwmark", mark, "table", vpnTable, "pref", vpnPref},
		{"ip", "rule", "add", "table", "main", "suppress_prefixlength", "0", "pref", lanPref},
	} {
		if err := sh(ctx, cmd[0], cmd[1:]...); err != nil {
			down()
			return nil, err
		}
	}
	// The tunnel carries IPv4 only: its exit is the server, and a server without
	// IPv6 cannot reach an IPv6 address. So IPv6 is refused here, at once, which
	// makes programs use IPv4 and keeps anything from slipping past the tunnel.
	// A machine without IPv6 needs none of that.
	for _, cmd := range [][]string{
		{"ip", "-6", "route", "add", "unreachable", "default", "table", vpnTable},
		{"ip", "-6", "rule", "add", "not", "fwmark", mark, "table", vpnTable, "pref", vpnPref},
		{"ip", "-6", "rule", "add", "table", "main", "suppress_prefixlength", "0", "pref", lanPref},
	} {
		if v6, _ := os.ReadFile("/proc/net/if_inet6"); len(v6) == 0 {
			break
		}
		if err := sh(ctx, cmd[0], cmd[1:]...); err != nil {
			down()
			return nil, fmt.Errorf("IPv6 would go around the tunnel, and could not be stopped (%v). Turn it off and try again: sudo sysctl -w net.ipv6.conf.all.disable_ipv6=1", err)
		}
	}
	// Name lookups through the tunnel too, where systemd-resolved is in charge
	// (the setting disappears with the interface). Elsewhere the system's
	// resolver stays as it is.
	if sh(ctx, "resolvectl", "dns", vpnDev, "1.1.1.1", "8.8.8.8") == nil {
		_ = sh(ctx, "resolvectl", "domain", vpnDev, "~.")
	} else {
		say(warn, "Without systemd-resolved, this machine goes on asking the DNS server it is set to.\nIf that is one on the local network, such as the router, it still sees the names of the sites you visit.")
	}
	return down, nil
}

func vpnRules(verb string) {
	for _, family := range []string{"-4", "-6"} {
		for _, pref := range []string{vpnPref, lanPref} {
			_ = exec.Command("ip", family, "rule", verb, "pref", pref).Run()
		}
	}
	if verb == "del" {
		// The IPv6 refusal is not tied to the interface, so it does not go with it.
		_ = exec.Command("ip", "-6", "route", "flush", "table", vpnTable).Run()
	}
}

// asInvokingUser makes this root process touch files as the user who ran sudo,
// and points -dir at that user's session, so VPN mode uses the same linked
// device as their ordinary client and every file it writes stays theirs. Root's
// network powers are kept; only its file-access identity changes.
func asInvokingUser() error {
	uid, _ := strconv.Atoi(os.Getenv("SUDO_UID"))
	gid, _ := strconv.Atoi(os.Getenv("SUDO_GID"))
	u, err := user.LookupId(strconv.Itoa(uid))
	if uid == 0 || err != nil {
		return nil // really root, not sudo: root's own files
	}
	// For every thread of the process, which Go only does without cgo.
	if _, _, e := syscall.AllThreadsSyscall(unix.SYS_SETFSGID, uintptr(gid), 0, 0); e == syscall.ENOTSUP {
		return errors.New("this build of fresta cannot run the VPN. Build it with: CGO_ENABLED=0 go build -o fresta .")
	} else if e != 0 {
		return fmt.Errorf("cannot act as %s for files: %v", u.Username, e)
	}
	if _, _, e := syscall.AllThreadsSyscall(unix.SYS_SETFSUID, uintptr(uid), 0, 0); e != 0 {
		return fmt.Errorf("cannot act as %s for files: %v", u.Username, e)
	}
	if *dir == defaultDir() {
		*dir = filepath.Join(u.HomeDir, ".config", "fresta")
		sudoUser = u.Username
	}
	return nil
}
