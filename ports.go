package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"fresta/core"
)

// What other programs on the server's machine have of the ports it needs, and how
// it gets along with the most common of them, a WireGuard server. All of this
// needs root; the server itself does not run as root.

const wireGuard = "WireGuard"

// ownRule goes above a rule that sends everything on UDP port 53 to WireGuard. It
// lets through to this server what is not WireGuard's: each of its packets starts
// with a number from 1 to 4 and three zeros, which neither a DNS question nor
// QUIC does. So the port works for both.
var ownRule = []string{
	"PREROUTING", "-p", "udp", "--dport", "53",
	"-m", "u32", "!", "--u32", "0>>22&0x3C@8=0x01000000,0x02000000,0x03000000,0x04000000",
	"-m", "comment", "--comment", "fresta", "-j", "ACCEPT",
}

func natTable(ctx context.Context, args ...string) error {
	return sh(ctx, "iptables", append([]string{"-w", "5", "-t", "nat"}, args...)...)
}

// sharePort53 makes room for this server on UDP port 53 if a firewall rule sends
// that port to WireGuard, and reports whether it did. Any other program is left
// alone: it would lose the port.
func sharePort53(ctx context.Context) bool {
	rule := portRule(ctx)
	to := ruleOption(rule, "--to-ports")
	if to == "" || portHolder(ctx, "udp", to) != wireGuard {
		return false
	}
	unsharePort53(ctx) // one that is there is below that rule, and does nothing
	if err := natTable(ctx, append([]string{"-I"}, ownRule...)...); err != nil {
		fmt.Fprintln(os.Stderr, "fresta: could not share UDP port 53 with WireGuard:", err)
		return false
	}
	return true
}

func unsharePort53(ctx context.Context) {
	for natTable(ctx, append([]string{"-D"}, ownRule...)...) == nil {
	}
}

// portsCommand is what the service runs as root when it starts and after it ends.
func portsCommand(ctx context.Context, words []string) error {
	switch strings.Join(words, " ") {
	case "open":
		if sharePort53(ctx) {
			fmt.Println("UDP port 53 is shared with WireGuard.")
		}
		return nil
	case "close":
		unsharePort53(ctx)
		return nil
	}
	return fmt.Errorf("there is no command %q. See: ./fresta help", command)
}

const takenVar = "FRESTA_TAKEN"

// taken returns what root found out before it started this process, or finds it
// out here.
func taken(ctx context.Context) core.Taken {
	var t core.Taken
	if known := os.Getenv(takenVar); known != "" {
		_ = json.Unmarshal([]byte(known), &t)
		return t
	}
	return core.Taken{
		TCP443: portHolder(ctx, "tcp", "443"), UDP443: portHolder(ctx, "udp", "443"),
		UDP53: portHolder(ctx, "udp", "53"), Rule53: portRule(ctx),
	}
}

func takenEnv(ctx context.Context) string {
	b, _ := json.Marshal(taken(ctx))
	return takenVar + "=" + string(b)
}

// portHolder names the other program that has a port of this machine, or returns "".
func portHolder(ctx context.Context, proto, port string) string {
	if os.Geteuid() != 0 {
		return "" // its name would be missing, which is how WireGuard is told
	}
	out, _ := exec.CommandContext(ctx, "ss", "-Hlnp", "--"+proto, "sport = :"+port).Output()
	return holderIn(string(out), proto)
}

func holderIn(list, proto string) string {
	for line := range strings.Lines(list) {
		f := strings.Fields(line)
		if len(f) < 4 || strings.HasPrefix(f[3], "127.") || strings.HasPrefix(f[3], "[::1]") || strings.Contains(f[3], "%lo:") {
			continue // for this machine itself, such as a DNS cache
		}
		_, name, named := strings.Cut(line, `users:(("`)
		name, _, _ = strings.Cut(name, `"`)
		switch {
		case !named && proto == "udp":
			return wireGuard // the kernel itself, that is
		case !named:
			return "another program"
		case name != "fresta":
			return name
		}
	}
	return ""
}

// portRule is the firewall rule of this machine that sends UDP port 53 from the
// internet elsewhere, before the server sees it, or "".
func portRule(ctx context.Context) string {
	// ponytail: iptables only; a redirect made with nft itself goes unseen, and
	// the check then speaks of a firewall in general.
	out, _ := exec.CommandContext(ctx, "iptables", "-w", "5", "-t", "nat", "-S", "PREROUTING").Output()
	return redirectOf53(string(out))
}

func redirectOf53(rules string) string {
	for rule := range strings.Lines(rules) {
		rule = strings.TrimSpace(rule)
		if ruleOption(rule, "--comment") == "fresta" {
			return "" // ownRule: what comes after it is not in the way
		}
		// One for a single sender, like a VPN's client, is not in the way either.
		if ruleOption(rule, "-p") != "udp" || ruleOption(rule, "-s") != "" || !slices.Contains([]string{"REDIRECT", "DNAT"}, ruleOption(rule, "-j")) {
			continue
		}
		for _, ports := range strings.Split(ruleOption(rule, "--dport", "--dports"), ",") {
			first, last, isRange := strings.Cut(ports, ":")
			if !isRange {
				last = first
			}
			a, err1 := strconv.Atoi(first)
			b, err2 := strconv.Atoi(last)
			if err1 == nil && err2 == nil && a <= 53 && 53 <= b {
				return rule
			}
		}
	}
	return ""
}

// ruleOption returns what follows one of the options in a rule, or "".
func ruleOption(rule string, options ...string) string {
	f := strings.Fields(rule)
	for i, w := range f[:max(len(f)-1, 0)] {
		if slices.Contains(options, w) {
			return f[i+1]
		}
	}
	return ""
}
