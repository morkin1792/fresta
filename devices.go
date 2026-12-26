package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fresta/core"
)

// Who is connected. The service writes it down every other second, in memory
// (/run), where "fresta server devices" reads it.

const watchEvery = 2 * time.Second

func devicesPath(dir string) string { return filepath.Join(dir, "devices.json") }

func saveDevices(dir string, clients []core.ClientInfo) {
	b, err := json.Marshal(clients)
	if err != nil {
		return
	}
	path := devicesPath(dir)
	if os.WriteFile(path+".new", b, 0o600) == nil {
		_ = os.Rename(path+".new", path)
	}
}

func readDevices() ([]core.ClientInfo, error) {
	path := devicesPath("/run/fresta")
	fi, err := os.Stat(path)
	if err != nil || time.Since(fi.ModTime()) > 5*watchEvery {
		return nil, errors.New("the server is not running. Start it with: sudo systemctl restart fresta")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var clients []core.ClientInfo
	return clients, json.Unmarshal(b, &clients)
}

// devices shows who is connected, live on a terminal.
func devices(ctx context.Context) error {
	if done, err := viaService(ctx, "devices"); done {
		return err
	}
	if *dir != svcState {
		return errors.New("a server that is not installed as a service shows who is connected in its own window")
	}
	last := map[string]core.ClientInfo{}
	for drawn := 0; ; {
		clients, err := readDevices()
		if err != nil {
			return err
		}
		lines := deviceLines(clients, last)
		if !onTerminal {
			showln(strings.Join(lines, "\n"))
			return nil
		}
		lines = append(lines, "", tint(grey, "Updates by itself. Press Enter to leave."))
		redraw(&drawn, lines)
		next, stop := context.WithTimeout(ctx, watchEvery)
		_, entered := nextLine(next.Done())
		waited := next.Err() == context.DeadlineExceeded
		stop()
		if entered || !waited { // Enter, or no terminal any more
			return ctx.Err()
		}
	}
}

// redraw prints lines over the ones it printed before.
func redraw(drawn *int, lines []string) {
	wipe(drawn)
	showln(strings.Join(lines, "\n"))
	*drawn = len(lines)
}

// wipe clears the lines that redraw printed; the cursor is right below them.
func wipe(drawn *int) {
	if *drawn > 0 {
		fmt.Printf("\033[%dA\033[J", *drawn)
	}
	*drawn = 0
}

// deviceLines describes the clients of a server. last holds them as they were at
// the previous look, for the rates, and is brought up to date.
func deviceLines(clients []core.ClientInfo, last map[string]core.ClientInfo) []string {
	n := 0
	for _, c := range clients {
		n += len(c.Devices)
	}
	lines := []string{fmt.Sprintf("👥 Devices connected: %d", n)}
	for _, c := range clients {
		was, seen := last[c.Who]
		if !seen {
			was = c
		}
		last[c.Who] = c
		who := "  👤 " + c.Who
		if c.By != "" {
			who += ", added by " + c.By
		}
		lines = append(lines, "", who)
		if !c.Connected {
			lines = append(lines, fmt.Sprintf("     ⏳ connection lost %s ago, may be back", time.Since(c.Lost).Round(time.Second)))
		}
		for _, d := range c.Devices {
			lines = append(lines, "     📱 "+deviceText(d))
		}
		per := int64(watchEvery / time.Second)
		lines = append(lines, fmt.Sprintf("     📊 now ↓ %s  ↑ %s   in total ↓ %s  ↑ %s",
			rate((c.Down-was.Down)/per), rate((c.Up-was.Up)/per), amount(c.Down), amount(c.Up)))
	}
	return lines
}

// deviceText describes a connection.
func deviceText(d core.Device) string {
	text := "by " + d.How
	if d.From != "" {
		text += ", from " + d.From
	}
	return text + ", for " + time.Since(d.Since).Round(time.Second).String()
}
