package main

import (
	"bufio"
	"io"
	"os"
	"strings"
	"testing"

	"fresta/core"
)

func TestParseWays(t *testing.T) {
	for line, want := range map[string]string{
		"1": "https", "2,3": "whatsapp dns", "3 1": "https dns", "123": "https whatsapp dns",
		"": "bad", "4": "bad", "1,4": "bad", "all": "bad", ",": "bad",
	} {
		ways, ok := parseWays(line)
		got := strings.Join(ways, " ")
		if !ok {
			got = "bad"
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", line, got, want)
		}
	}
}

func TestOffers(t *testing.T) {
	codes := &core.DNSConfig{}
	for name, c := range map[string]struct {
		cfg  core.ServerConfig
		want string
	}{
		"from before ways could be chosen": {core.ServerConfig{DNS: codes}, "https whatsapp dns"},
		"without access codes":             {core.ServerConfig{}, "whatsapp"},
		"one chosen":                       {core.ServerConfig{DNS: codes, Ways: []string{"dns"}}, "dns"},
		"interrupted before the address":   {core.ServerConfig{Ways: []string{"https", "whatsapp"}}, "whatsapp"},
	} {
		var got []string
		for _, w := range []string{core.WayHTTPS, core.WayWhatsApp, core.WayDNS} {
			if c.cfg.Offers(w) {
				got = append(got, w)
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestSubdomainOf(t *testing.T) {
	for typed, want := range map[string]string{
		"Example.com": "t.example.com", "example.com.br": "t.example.com.br",
		"com": "", "https://example.com": "", "exa mple.com": "",
	} {
		if got := subdomainOf(typed); got != want {
			t.Errorf("%q: got %q, want %q", typed, got, want)
		}
	}
}

func TestRedirectOf53(t *testing.T) {
	for rule, found := range map[string]bool{
		"-A PREROUTING -i eth0 -p udp -m multiport --dports 51820,53 -m comment --comment simplewire -j REDIRECT --to-ports 443": true,
		"-A PREROUTING -p udp -m udp --dport 50:60 -j DNAT --to-destination 10.0.0.2":                                            true,
		"-A PREROUTING -i eth0 -p udp -m udp --dport 5353 -j REDIRECT --to-ports 443":                                            false,
		"-A PREROUTING -i eth0 -p tcp -m tcp --dport 53 -j REDIRECT --to-ports 443":                                              false,
		"-A PREROUTING -s 10.27.27.4/32 -i wg0 -p udp -m udp --dport 53 -j DNAT --to-destination 10.27.27.2":                     false,
		"-A PREROUTING -i eth0 -p udp -m udp --dport 53 -j ACCEPT":                                                               false,
		"-P PREROUTING ACCEPT": false,
	} {
		if got := redirectOf53("-P PREROUTING ACCEPT\n" + rule + "\n"); got != "" != found {
			t.Errorf("%q: got %q", rule, got)
		}
	}
	taking := "-A PREROUTING -i eth0 -p udp -m udp --dport 53 -j REDIRECT --to-ports 443\n"
	own := "-A " + strings.Join(ownRule, " ") + "\n"
	if got := redirectOf53(own + taking); got != "" {
		t.Errorf("below our own rule: got %q", got)
	}
	if got := redirectOf53(taking + own); got == "" {
		t.Error("above our own rule: not found")
	}
}

func TestHolderIn(t *testing.T) {
	for line, want := range map[string]string{
		`UNCONN 0 0 0.0.0.0:443 0.0.0.0:*`:                                                       wireGuard,
		`UNCONN 0 0 154.0.0.1:53 0.0.0.0:* users:(("fresta",pid=9,fd=13))`:                       "",
		`UNCONN 0 0 127.0.0.53%lo:53 0.0.0.0:* users:(("systemd-resolve",pid=3,fd=18))`:          "",
		`UNCONN 0 0 0.0.0.0:53 0.0.0.0:* users:(("dnsmasq",pid=3,fd=18),("dnsmasq",pid=4,fd=1))`: "dnsmasq",
		"": "",
	} {
		if got := holderIn(line+"\n", "udp"); got != want {
			t.Errorf("%q: got %q, want %q", line, got, want)
		}
	}
}

// A line goes to who asks next, also when the one who asked first gave up.
func TestNextLine(t *testing.T) {
	r, w := io.Pipe()
	defer func(was *bufio.Scanner) { stdin = was }(stdin)
	stdin = bufio.NewScanner(r)
	gone := make(chan struct{})
	close(gone)
	if line, ok := nextLine(gone); ok {
		t.Fatalf("got %q from nobody", line)
	}
	go func() {
		_, _ = io.WriteString(w, "one\n")
		_, _ = io.WriteString(w, " two \n")
		w.Close()
	}()
	for _, want := range []string{"one", "two", "", ""} {
		if line, ok := nextLine(nil); line != want || ok != (want != "") {
			t.Fatalf("got %q, %v; want %q", line, ok, want)
		}
	}
}

// An SSH connection that comes through the tunnel comes from this machine itself.
func TestFromHere(t *testing.T) {
	for ssh, want := range map[string]bool{
		"203.0.113.7 50000 203.0.113.7 22": true,  // to its public address
		"127.0.0.1 50000 10.0.0.4 22":      true,  // one of its own
		"198.51.100.1 50000 10.0.0.4 22":   true,  // its public address, which the hosting company translates
		"192.0.2.9 50000 203.0.113.7 22":   false, // from elsewhere
		"":                                 false,
	} {
		if got := fromHere(ssh, "198.51.100.1"); got != want {
			t.Errorf("%q: got %v", ssh, got)
		}
	}
}

// The last part of the setup, for every choice of ways.
func TestNextSteps(t *testing.T) {
	defer func(d string) { *dir = d }(*dir)
	for _, ways := range [][]string{nil, {core.WayWhatsApp}, {core.WayHTTPS}, {core.WayHTTPS, core.WayWhatsApp, core.WayDNS}} {
		*dir = t.TempDir()
		cfg := &core.ServerConfig{Ways: ways}
		if len(ways) > 0 && ways[0] == core.WayHTTPS {
			if err := cfg.SetupDNS("", "203.0.113.7"); err != nil {
				t.Fatal(err)
			}
		}
		if err := cfg.Save(configPath()); err != nil {
			t.Fatal(err)
		}
		if err := nextSteps(t.Context()); err != nil {
			t.Errorf("%v: %v", ways, err)
		}
	}
}

// Undoing a setup leaves alone what happened meanwhile: devices that joined or were removed.
func TestUndoSetup(t *testing.T) {
	path := t.TempDir() + "/server.json"
	if err := undoSetup(path); err != nil { // the setup was not changed
		t.Fatal(err)
	}
	c := &core.ServerConfig{Ways: []string{core.WayHTTPS}}
	if err := c.SetupDNS("t.example.com", "203.0.113.7"); err != nil || c.AddDNSUser("rui") != nil || c.Save(path+kept) != nil {
		t.Fatal(err)
	}
	host := c.DNS.Host()
	if err := c.SetupDNS("x.example.com", "203.0.113.8"); err != nil || c.AddDNSUser("maria") != nil {
		t.Fatal(err)
	}
	c.Ways = []string{core.WayDNS}
	delete(c.DNS.Users, "rui")
	c.Keys = []core.Key{{Client: "maria", Token: "00"}}
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := undoSetup(path); err != nil {
		t.Fatal(err)
	}
	c, err := core.LoadServerConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	_, rui := c.DNS.Users["rui"]
	if c.DNS.Host() != host || !c.Offers(core.WayHTTPS) || c.Offers(core.WayDNS) || c.Devices("maria") != 1 || rui {
		t.Errorf("%+v, %+v", c, c.DNS)
	}
	if _, err := os.Stat(path + kept); err == nil {
		t.Error("the copy is still there")
	}
}
