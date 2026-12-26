package core

import (
	"context"
	"errors"
	"time"
)

// modeDirect is every way straight to the server, on port 443 (ModeHTTPS) or 53
// (the first part of ModeDNS), tried once. RunAuto starts with it. Outside this
// package it is one of those two.
const modeDirect Mode = "direct"

// errAgain ends a Run inside RunAuto when it is time to look at every way anew.
var errAgain = errors.New("trying every way again")

// RunAuto keeps a tunnel up until ctx ends by the best way that works on the
// network the device is on, and looks again whenever that changes or the way in
// use stops working. The order is: straight to the server (with an access code),
// a video call, files, text, and then DNS (with an access code). WhatsApp is only
// connected to when its turn comes.
//
// If nothing works even once, it returns why the last way did not. With ask it
// already returns when the call did not work, for the user to choose what to do;
// after a first success it does not ask. Each way given up in the first round is
// reported as the state "fallback", with the reason. If WhatsApp has removed this
// device, it goes on with the access code alone, if there is one.
func (c *Client) RunAuto(ctx context.Context, ask bool) error {
	c.roam = true
	defer func() { c.roam = false }()
	a := auto{
		code: c.access() != nil, ask: ask,
		letIn: func() bool { return c.letIn },
		run:   func(m Mode) error { return c.Run(ctx, m) },
		files: func() bool { return c.FilesAvailable(ctx) },
		own:   c.OwnNumber,
		skip: func(err error) {
			if !c.wasUp {
				c.state("fallback", err.Error())
			}
		},
	}
	if c.s != nil {
		a.join = func(patient bool) error { return c.join(ctx, patient) }
	}
	for {
		a.code = a.code && c.access() != nil // a bad one is dropped
		err := a.round()
		var no *JoinError
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &no) && (no.Why == JoinFull || no.Why == JoinGone):
			return err // for the user to decide
		case errors.Is(err, errAgain):
			a.ask = a.ask && !c.wasUp
			continue
		case errors.Is(err, ErrUnlinked) && a.code:
			c.state("notice", "unlinked")
			c.s, a.join = nil, nil
			continue
		case errors.Is(err, ErrUnlinked), !c.wasUp && !c.Patient, c.s == nil && errors.Is(err, ErrDNSDenied), a.silent >= 5:
			return err
		}
		c.fails++
		if c.s != nil && !c.s.online() {
			c.fails = 2 // no calls are being placed, so there is no harm in keeping at it
		}
		c.state("reconnecting", err.Error())
		wait := retryDelay(c.fails)
		if c.s == nil {
			wait = min(wait, codeRetry)
		}
		c.pause(ctx, wait)
	}
}

// auto is one RunAuto: what it has to work with.
type auto struct {
	code, ask bool  // code: there is an access code, and the server has not refused it
	denied    error // how it did, while WhatsApp has not let this device in either,
	silent    int   // and how many times in a row the server did not even answer there
	letIn     func() bool
	run       func(Mode) error
	join      func(patient bool) error // connects to WhatsApp; patient: keeps trying. nil without WhatsApp
	files     func() bool
	own       func() bool
	skip      func(why error)
}

// round tries every way once, the best first, until one does not merely turn out
// to be unavailable.
func (a *auto) round() error {
	var un *UnavailableError
	if a.code {
		err := a.run(modeDirect)
		if errors.Is(err, ErrDNSDenied) {
			a.code, a.denied = false, err
		} else if !errors.As(err, &un) {
			return err
		}
		if a.join == nil && !a.code {
			return err
		}
		a.skip(err)
	}
	if a.join == nil {
		return a.run(ModeDNS)
	}
	err := a.join(!a.code && a.denied == nil)
	switch {
	case errors.Is(err, ErrUnlinked), errors.Is(err, errAgain):
		return err
	case err != nil && a.denied != nil: // no WhatsApp here, and that is all there was left
		return a.denied
	case err == nil:
		err = a.run(ModeCall)
		if a.letIn() {
			a.denied, a.silent = nil, 0
		}
		if !errors.As(err, &un) {
			return err
		}
		if un.NoAnswer && a.denied != nil { // the server does not answer a number that it does not let in
			a.silent++
			return a.denied
		}
		if a.ask {
			return err
		}
		// A server that does not answer is no better reached by messages; one on
		// another number takes calls only.
		if un.NoAnswer || !a.own() {
			break
		}
		a.skip(err)
		if a.files() {
			if err = a.run(ModeFiles); !errors.As(err, &un) {
				return err
			}
			a.skip(err)
		}
		if err = a.run(ModeText); !errors.As(err, &un) {
			return err
		}
	}
	if !a.code {
		return err
	}
	a.skip(err)
	if err = a.run(ModeDNS); errors.Is(err, ErrDNSDenied) {
		a.code, a.denied = false, err
	}
	return err
}

// join connects to WhatsApp. If patient it keeps trying: the device may just have
// no signal, and there is no other way.
func (c *Client) join(ctx context.Context, patient bool) error {
	select {
	case <-c.s.unlinked:
		return ErrUnlinked
	default:
	}
	if c.joined {
		// The connection may be dead without knowing it, on a network left behind.
		if c.s.refresh(ctx); c.s.online() || ctx.Err() != nil {
			return ctx.Err()
		}
		err := errors.New(NoWhatsApp + "no answer")
		if patient {
			c.state("reconnecting", err.Error())
			return errAgain
		}
		return err
	}
	if patient {
		err := c.Login(ctx)
		c.joined = err == nil
		return err
	}
	if held := time.Until(time.Unix(c.s.holdOff.Load(), 0)); held > 0 {
		return errors.New(NoWhatsApp + "it has to be left alone for " + held.Round(time.Minute).String())
	}
	sctx, moved := c.connecting(ctx, 90*time.Second)
	err := c.s.Connect(sctx)
	switch {
	case moved() && err != nil:
		c.s.wa.Disconnect() // so that the next try starts afresh
		return errAgain
	case err != nil && !errors.Is(err, ErrUnlinked):
		c.s.wa.Disconnect()
		return errors.New(NoWhatsApp + err.Error())
	}
	c.joined = err == nil
	return err
}

// pause waits before the next try, for as long as d or until something changes.
func (c *Client) pause(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-c.kick:
		c.fails = 0
	case <-c.back:
		c.fails = 0
	case <-ctx.Done():
	}
}
