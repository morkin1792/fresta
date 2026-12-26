//go:build !linux

package main

import (
	"context"
	"errors"

	"fresta/core"
)

// Stand-ins for vpn_linux.go, so that the rest builds on macOS and Windows. They
// are never reached: run refuses -vpn there.
const vpnMark = 0

func asInvokingUser() error { return errors.ErrUnsupported }

func vpnUp(context.Context, *core.Client) (func(), error) { return nil, errors.ErrUnsupported }

func vpnRules(string) {}

// For keep_linux.go: there is no timer here.
func lockLogin() bool                { return true }
func keepLater(context.Context)      {}
func keep(ctx context.Context) error { return errors.ErrUnsupported }
