//go:build unix

package core

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A stopped interface must let go of its file descriptor: the number goes to the
// next file or socket the program opens, and whoever still used the old one would
// take that one's data, or write into it.
func TestTUNLetsGo(t *testing.T) {
	for !tunLetsGo(t) {
	}
}

// tunLetsGo reports whether it could look: something that an earlier test left running may
// have taken the number at that moment, and is not to lose it.
func tunLetsGo(t *testing.T) bool {
	pair := func() [2]int {
		p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := pair()
	stop, err := (&Client{}).ServeTUN(old[0], 1500)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // it waits for a packet
	stop()

	next := pair()
	defer unix.Close(next[1])
	if next[0] != old[0] { // the number is free again
		if _, err := unix.FcntlInt(uintptr(old[0]), unix.F_GETFD, 0); err == nil {
			unix.Close(next[0])
			unix.Close(old[1])
			return false
		}
		if err := unix.Dup2(next[0], old[0]); err != nil {
			t.Fatal(err)
		}
		unix.Close(next[0])
	}
	defer unix.Close(old[0])
	if _, err := unix.Write(next[1], make([]byte, 40)); err != nil {
		t.Fatal(err)
	}
	unix.Write(old[1], make([]byte, 40)) // one more packet for the old interface
	unix.Close(old[1])
	time.Sleep(100 * time.Millisecond)
	if n, _, err := unix.Recvfrom(old[0], make([]byte, 100), unix.MSG_DONTWAIT); n != 40 {
		t.Fatalf("the old interface took a packet of the new one (read %d, %v)", n, err)
	}
	return true
}
