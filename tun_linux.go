package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// openTUN attaches to the TUN interface name (IFF_TUN, no packet info header)
// and returns its file descriptor. Create the interface first:
//
//	sudo ip tuntap add dev wp0 mode tun user $USER
func openTUN(name string) (int, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("open /dev/net/tun: %w", err)
	}
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		unix.Close(fd)
		return 0, err
	}
	ifr.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		unix.Close(fd)
		return 0, fmt.Errorf("attach tun %s: %w", name, err)
	}
	return fd, nil
}
