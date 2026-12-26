//go:build tools

package main

// Keeps gomobile's runtime package in go.mod; `gomobile bind` needs it.
import _ "golang.org/x/mobile/bind"
