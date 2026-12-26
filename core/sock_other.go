//go:build !linux

package core

import "errors"

// Socket marks are Linux's, and so is the VPN mode that needs them.
func setSocketMark(uintptr, int) error { return errors.ErrUnsupported }

// tuneTCP only speeds things up, so other systems go without.
func tuneTCP(uintptr) {}

func smallSegments(uintptr) {}

// lockFile keeps two processes from changing a file at once, on Linux only.
func lockFile(string) (unlock func()) { return func() {} }
