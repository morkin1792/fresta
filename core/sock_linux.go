package core

import (
	"os"

	"golang.org/x/sys/unix"
)

func setSocketMark(fd uintptr, mark int) error {
	return unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, mark)
}

// tuneTCP sets up a socket for carrying many flows at once: BBR where the kernel
// has it, as stray loss would cost far more speed without, and little unsent data
// waiting in the kernel, where a small flow could not overtake a large one. Both
// are only improvements, so failing is fine.
func tuneTCP(fd uintptr) {
	_ = unix.SetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION, "bbr")
	_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, 128<<10)
}

// smallSegments has the other end of a TCP connection send at most 1240 bytes at once.
func smallSegments(fd uintptr) {
	_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_MAXSEG, 1240)
}

// lockFile waits until nobody else, in this process or another, holds the lock of that
// file, and takes it. Where that is not possible it goes on without.
func lockFile(path string) (unlock func()) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_EX)
	return func() { f.Close() }
}
