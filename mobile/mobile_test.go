package mobile

import (
	"context"
	"testing"
	"time"
)

type silent struct{}

func (silent) OnState(string, string)                   {}
func (silent) OnCode(string)                            {}
func (silent) BindSocket(int)                           {}
func (silent) AppOf(bool, string, int, string, int) int { return -1 }
func (silent) OnNetwork(string) bool                    { return false }

// Without a login there is nothing to keep, and a tunnel does not wait for it.
func TestKeepLinked(t *testing.T) {
	tun := NewTunnel(t.TempDir(), silent{})
	if gone, err := tun.KeepLinked(); gone || err != nil {
		t.Fatal(gone, err)
	}
	tun.StopKeeping() // none in progress
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { <-ctx.Done(); close(done) }()
	tun.keepStop = func() { cancel(); <-done }
	tun.StopKeeping()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("still going on")
	}
}
