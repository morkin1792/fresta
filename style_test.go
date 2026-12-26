package main

import (
	"strings"
	"testing"
)

func TestPaint(t *testing.T) {
	texts := []string{generalHelp, "\n\n", "A question? (y/N): ", "\n--- Step 1 of 2: x ---\n\n  1) one\n        more\n✅ done: sudo ./fresta server install\n"}
	for _, h := range commandHelp {
		texts = append(texts, h.text)
	}
	for _, text := range texts {
		if got := escapes.ReplaceAllString(paint(true, "", text), ""); got != text {
			t.Errorf("the words changed: %q", got)
		}
		if paint(false, "", text) != text || good.format(false, text) != text {
			t.Error("colours where there are none")
		}
	}
	for line, want := range map[string]string{
		"    203.0.113.7/abcdefghijklmnopqrstuvwxyz": magenta + "    203",
		"❌ no": red + "❌ no",
		"Connect with: sudo ./fresta client connect. Then go on.": cyan + "sudo ./fresta client connect" + plain + ". Then",
		"For another: sudo fresta server clients code owner":      cyan + "sudo fresta server clients code owner" + plain,
		"  -socks address   a proxy":                              cyan + "  -socks" + plain,
		"Go on? ":                                                 bold + "Go on? ",
	} {
		if got := paint(true, "", line); !strings.Contains(got, want) {
			t.Errorf("%q does not have %q", got, want)
		}
	}
	if got := fit(20, green+"● connected"+plain, "now", "running 5s"); visible(got) != 17 {
		t.Errorf("a line of %d", visible(got))
	}
}
