package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"fresta/core"
)

// WhatsApp removes a linked device that is not used for about 30 days. A client that runs
// sees to that by itself; for the weeks in which nobody starts it, there is a timer of the
// user's own systemd. The server needs none: its service is always connected.

const (
	keepName = "fresta-keep"
	keepUnit = `[Unit]
Description=Keeps this computer linked to WhatsApp for fresta

[Service]
Type=oneshot
ExecStart=%s client keep
`
	keepTimer = `[Unit]
Description=Keeps this computer linked to WhatsApp for fresta

[Timer]
OnCalendar=00/6:00
RandomizedDelaySec=1h
Persistent=true

[Install]
WantedBy=timers.target
`
)

// sudoUser is who ran sudo, when -dir is that user's usual folder.
var sudoUser string

// lockLogin takes the client's WhatsApp login for this program until it ends, and reports
// whether it was free: two connections with one login throw each other out.
func lockLogin() bool {
	f, err := os.OpenFile(filepath.Join(*dir, "client.db.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return true // no reason not to go on
	}
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		f.Close()
		return false
	}
	loginLock = f
	return true
}

var loginLock *os.File // kept open: the lock goes with it

// keepLater makes the timer, if it is not there yet. Whoever turned it off keeps it off.
func keepLater(ctx context.Context) {
	self, err := os.Executable()
	if _, noSystemd := os.Stat("/run/systemd/system"); err != nil || noSystemd != nil || sudoUser == "" && *dir != defaultDir() {
		return
	}
	units := filepath.Join(filepath.Dir(*dir), "systemd", "user")
	service, timer := filepath.Join(units, keepName+".service"), filepath.Join(units, keepName+".timer")
	text := fmt.Sprintf(keepUnit, strings.NewReplacer("%", "%%", "$", "$$").Replace(strconv.Quote(self)))
	was, _ := os.ReadFile(service)
	wasTimer, _ := os.ReadFile(timer)
	if string(was) == text && string(wasTimer) == keepTimer {
		return
	}
	_, had := os.Stat(timer)
	if os.MkdirAll(units, 0o755) != nil || os.WriteFile(timer, []byte(keepTimer), 0o644) != nil || os.WriteFile(service, []byte(text), 0o644) != nil {
		return
	}
	systemctl := func(args ...string) error {
		if sudoUser != "" {
			return sh(ctx, "systemctl", append([]string{"--user", "--machine=" + sudoUser + "@.host"}, args...)...)
		}
		return sh(ctx, "systemctl", append([]string{"--user"}, args...)...)
	}
	err = systemctl("daemon-reload")
	if had == nil { // only this program's place or the times have changed
		_ = systemctl("try-restart", keepName+".timer")
		return
	}
	if err = errors.Join(err, systemctl("enable", "--now", keepName+".timer")); err != nil {
		_ = os.Remove(service) // so that the next start tries again
		_ = os.Remove(timer)
		return
	}
	say(tell, "WhatsApp unlinks a computer that is not used for about 30 days. So that this one stays linked while you\ndo not use fresta, it now connects to WhatsApp for a moment every three days.\nTo stop that: systemctl --user disable --now %s.timer", keepName)
}

// keep is what the timer runs.
func keep(ctx context.Context) error {
	db := filepath.Join(*dir, "client.db")
	if !lockLogin() || !core.Linked(db) {
		return nil // a client is running, or there is nothing to keep
	}
	s, err := core.Open(ctx, db, logger("client"))
	if err != nil {
		return err
	}
	defer s.Discard()
	err = s.KeepLinked(ctx)
	if errors.Is(err, core.ErrUnlinked) {
		_ = exec.CommandContext(ctx, "notify-send", "fresta", "WhatsApp has unlinked this computer. To link it again: ./fresta client login").Run()
	}
	return err
}
