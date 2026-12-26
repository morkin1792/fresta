package main

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"
)

// Colours. What the program prints says by its words and marks what it is, and paint
// colours it by those, so no text needs to be written twice, and a pipe, a log or a
// terminal without colours (NO_COLOR) gets the same text plain.
const (
	bold    = "\x1b[1m"
	grey    = "\x1b[2m" // fainter than the text around it, on a light background too
	red     = "\x1b[31m"
	green   = "\x1b[32m"
	yellow  = "\x1b[33m"
	magenta = "\x1b[35m"
	cyan    = "\x1b[36m"
	plain   = "\x1b[0m"
)

var outColors, errColors = hasColors(os.Stdout), hasColors(os.Stderr)

func hasColors(f *os.File) bool {
	return isTerminal(f) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" && ansi(f)
}

// tint is text in a colour on standard output, for what paint cannot know.
func tint(color, text string) string {
	if !outColors || text == "" {
		return text
	}
	return color + text + plain
}

var (
	numbered = regexp.MustCompile(`^(\s*\d+\) )(.*)$`)
	optioned = regexp.MustCompile(`^(  -[a-z][\w-]*)(.*)$`)
	codeLine = regexp.MustCompile(`^    [\w.-]+/\w{20,}$`)
	// What the user can type: a command of this program, or another one that a text names.
	typed = regexp.MustCompile(`(?:sudo )?(?:\./)?fresta(?: -dir \S+)? (?:` + commandWords() + `)(?: (?:(?:add|code|remove|admin|end) [\w+-]+|` + commandWords() + `|[A-Z][A-Z-]+\b|\+NUMBER|24h|-code \S+|-socks \d+|-[a-z][a-z-]*))*` +
		`|\./fresta\b|sudo (?:\./)?fresta\b|sudo (?:journalctl|systemctl|sysctl|kill|rm) [^.,)\n]*|systemctl --user [^,)\n]*|curl -x \S+ \S+`)
	usageNote = regexp.MustCompile(`\(last 7 days: [^)]*\)`)
)

func commandWords() string {
	list := []string{"server", "client", "help", "add", "code", "number", "remove", "admin", "end", "move", "status", "whatsapp"}
	for name := range commandHelp {
		list = append(list, name)
	}
	slices.Sort(list)
	return `(?:` + strings.Join(slices.Compact(list), "|") + `)\b`
}

// paint colours a text for a terminal, line by line; base is the colour of what is nothing
// special, "" for that of the terminal.
func paint(on bool, base, text string) string {
	if !on {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		question := i == len(lines)-1 && strings.HasSuffix(line, " ") // the answer is typed after it
		lines[i] = paintLine(base, line, question)
	}
	return strings.Join(lines, "\n")
}

func paintLine(base, line string, question bool) string {
	text := strings.TrimSpace(line)
	begins := func(marks ...string) bool {
		return slices.ContainsFunc(marks, func(m string) bool { return strings.HasPrefix(text, m) })
	}
	switch {
	case text == "", strings.Contains(line, "\x1b"):
		return line
	case codeLine.MatchString(line):
		return bold + magenta + line + plain
	case begins("--- "), begins("🌿", "👥", "👤", "🔑 How"):
		return bold + cyan + line + plain
	case begins("✅", "🎉"):
		base = green
	case begins("❌"):
		base = red
	case begins("⚠️", "↩️", "⏳", "Warning:", "Note:"):
		base = yellow
	case begins("📊"):
		base = grey
	case strings.HasPrefix(line, "        "): // what explains the line above it
		base = grey
	case question:
		base = bold
	case line == text && strings.HasSuffix(text, ":") && len(text) < 40:
		base = bold
	}
	front := ""
	for _, form := range []*regexp.Regexp{numbered, optioned} {
		if m := form.FindStringSubmatch(line); m != nil {
			front, line = bold+cyan+m[1]+plain, m[2]
			break
		}
	}
	within := func(form *regexp.Regexp, color string) {
		line = form.ReplaceAllStringFunc(line, func(s string) string { return plain + color + s + plain + base })
	}
	within(typed, cyan)
	within(usageNote, grey)
	return front + base + line + plain
}

// The program's output goes through these, which are fmt's with colours.

func show(a ...any)                 { fmt.Print(paint(outColors, "", fmt.Sprint(a...))) }
func showf(format string, a ...any) { fmt.Print(paint(outColors, "", fmt.Sprintf(format, a...))) }
func showln(a ...any)               { fmt.Print(paint(outColors, "", fmt.Sprintln(a...))) }

// A kind of message about what goes on, see say.
type kind struct{ mark, color string }

var (
	going = kind{"›", grey} // something is being tried, or a detail
	good  = kind{"✓", green}
	tell  = kind{"•", ""} // worth knowing
	warn  = kind{"!", yellow}
	bad   = kind{"✗", red}
)

// format returns the message for the screen, with its mark in front of the first line.
func (k kind) format(on bool, text string) string {
	if !on {
		return text
	}
	body := strings.TrimLeft(text, "\n")
	first, rest, more := strings.Cut(body, "\n")
	out := text[:len(text)-len(body)] + bold + k.color + k.mark + plain + " " + paint(on, k.color, first)
	if more {
		if !strings.HasPrefix(rest, " ") { // else it is set in already
			rest = "  " + strings.ReplaceAll(rest, "\n", "\n  ")
		}
		out += "\n" + paint(on, grey, rest)
	}
	return out
}

// fit joins the parts that fit on one line of the screen; the first always stays.
func fit(width int, parts ...string) string {
	line := parts[0]
	for _, p := range parts[1:] {
		if width > 0 && visible(line)+3+visible(p) >= width {
			break
		}
		line += "   " + p
	}
	return line
}

var escapes = regexp.MustCompile("\x1b\\[[0-9;]*m")

func visible(s string) int { return utf8.RuneCountInString(escapes.ReplaceAllString(s, "")) }

func screenWidth() int {
	w, _, _ := term.GetSize(int(os.Stdout.Fd()))
	return w
}
