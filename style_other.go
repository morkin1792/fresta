//go:build !windows

package main

import "os"

func ansi(*os.File) bool { return true }
