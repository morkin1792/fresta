package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// ansi makes a Windows console understand colours, and reports whether it does.
func ansi(f *os.File) bool {
	var mode uint32
	h := windows.Handle(f.Fd())
	return windows.GetConsoleMode(h, &mode) == nil && windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
