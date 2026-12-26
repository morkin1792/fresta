package core

import (
	"encoding/binary"
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

// dnsAgain repeats data that the other side has not confirmed, in the DNS answers and
// questions that would carry nothing. KCP itself waits longer before each new try, and
// where a resolver loses a third of everything, as those of mobile operators can, one piece
// lost three times then holds up the whole connection for many seconds.
type dnsAgain struct {
	mu    sync.Mutex
	sent  map[uint32]*dnsSegment // not confirmed, by KCP's number
	una   uint32                 // all before this one are confirmed,
	done  map[uint32]bool        // and these
	least time.Duration          // the shortest time from sending to confirming lately
	seen  time.Time              // when the latest went out of those that are confirmed
	late  time.Duration          // by how much others overtook one that was not lost, the most lately
	idle  time.Time              // no use in looking for lost ones until then
	tune  atomic.Pointer[dnsTune]
}

func (a *dnsAgain) tuning() *dnsTune {
	if t := a.tune.Load(); t != nil {
		return t
	}
	return &dnsTuneUsual
}

type dnsSegment struct {
	data []byte    // with its KCP header
	at   time.Time // when it last went out,
	was  time.Time // and when before that
	n    int       // how often it was repeated here
}

const (
	kcpHead, kcpPush, kcpAck = 24, 81, 82
	kcpTS, kcpSN, kcpUna     = 8, 12, 16

	dnsAgainMost                 = 12 // times; the rest is up to KCP
	dnsAgainHeld                 = 2048
	dnsAgainSoonest, dnsAgainMax = 200 * time.Millisecond, time.Second
	dnsAgainOvertaken            = 60 * time.Millisecond
)

// kcpSegments calls f with each segment of a KCP packet.
func kcpSegments(p []byte, f func(cmd byte, sn uint32, segment []byte)) {
	for len(p) >= kcpHead {
		n := uint64(kcpHead) + uint64(binary.LittleEndian.Uint32(p[20:]))
		if n > uint64(len(p)) {
			return
		}
		f(p[4], binary.LittleEndian.Uint32(p[kcpSN:]), p[:n])
		p = p[n:]
	}
}

// out takes note of a packet that is sent.
func (a *dnsAgain) out(p []byte, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	kcpSegments(p, func(cmd byte, sn uint32, segment []byte) {
		if cmd != kcpPush {
			return
		}
		if s := a.sent[sn]; s != nil {
			s.data, s.was, s.at, s.n = append(s.data[:0], segment...), s.at, now, 1
		} else if len(a.sent) < dnsAgainHeld {
			if a.sent == nil {
				a.sent = map[uint32]*dnsSegment{}
			}
			a.sent[sn] = &dnsSegment{data: append([]byte(nil), segment...), at: now}
		}
	})
}

// in takes note of what a packet that came confirms.
func (a *dnsAgain) in(p []byte, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	kcpSegments(p, func(cmd byte, sn uint32, segment []byte) {
		if s := a.sent[sn]; cmd == kcpAck && s != nil {
			// The time in it tells which copy came: the latest, or the one before.
			at := s.at
			if age := binary.LittleEndian.Uint32(s.data[kcpTS:]) - binary.LittleEndian.Uint32(segment[kcpTS:]); age != 0 {
				at = s.was
			}
			if at.After(a.seen) {
				a.seen, a.idle = at, time.Time{}
			}
			if a.late -= a.late / 256; !at.IsZero() {
				a.late = max(a.late, a.seen.Sub(at))
			}
			if d := now.Sub(s.at); s.n == 0 && (a.least == 0 || d < a.least) {
				a.least = d
			} else if s.n == 0 {
				a.least += (d - a.least) / 256 // forgets, in case the way has changed
			}
			delete(a.sent, sn)
			if a.done == nil {
				a.done = map[uint32]bool{}
			}
			a.done[sn] = true
		}
		if una := binary.LittleEndian.Uint32(segment[kcpUna:]); int32(una-a.una) > 0 {
			a.una = una
			maps.DeleteFunc(a.sent, func(sn uint32, _ *dnsSegment) bool { return int32(sn-una) < 0 })
			maps.DeleteFunc(a.done, func(sn uint32, _ bool) bool { return int32(sn-una) < 0 })
		}
	})
}

// lost returns the oldest piece that must have been lost, or nil: others that went out
// well after it are confirmed. Unlike the time it takes, that also holds on a way that
// pauses for a second and then brings everything at once.
func (a *dnsAgain) lost(now time.Time) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	tune := a.tuning()
	if tune.Reorder == 0 || now.Before(a.idle) {
		return nil
	}
	most := max(millis(tune.Reorder), min(a.late*5/4, time.Second))
	p := a.repeat(now, func(s *dnsSegment) bool { return a.seen.Sub(s.at) > most })
	if p == nil {
		a.idle = now.Add(20 * time.Millisecond)
	}
	return p
}

// known reports whether a packet of KCP's holds only data that is confirmed, which is of no
// use any more, or that has at least gone out before, which can wait for what has not.
func (a *dnsAgain) known(p []byte) (confirmed, sent bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	tune := a.tuning()
	confirmed = tune.Reorder > 0 && len(p) >= kcpHead
	sent = confirmed
	kcpSegments(p, func(cmd byte, sn uint32, _ []byte) {
		done := cmd == kcpPush && (int32(sn-a.una) < 0 || a.done[sn])
		confirmed = confirmed && done
		sent = sent && (done || cmd == kcpPush && a.sent[sn] != nil)
	})
	return confirmed, sent
}

// next returns the oldest piece that should have been confirmed by now, or nil.
func (a *dnsAgain) next(now time.Time) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	tune := a.tuning()
	due := min(max(a.least*13/10, millis(tune.Soonest)), millis(tune.Latest))
	return a.repeat(now, func(s *dnsSegment) bool {
		if s.n < tune.Copies {
			return now.Sub(s.at) >= millis(tune.CopyAfter)
		}
		return now.Sub(s.at) > due
	})
}

func (a *dnsAgain) repeat(now time.Time, ready func(*dnsSegment) bool) []byte {
	var first *dnsSegment
	var number uint32
	for sn, s := range a.sent {
		if s.n < a.tuning().Most && ready(s) && (first == nil || int32(sn-number) < 0) {
			first, number = s, sn
		}
	}
	if first == nil {
		return nil
	}
	// The time in it comes back with the confirmation, and KCP learns the delay from it.
	ts := binary.LittleEndian.Uint32(first.data[kcpTS:]) + uint32(now.Sub(first.at).Milliseconds())
	binary.LittleEndian.PutUint32(first.data[kcpTS:], ts)
	first.was, first.at, first.n = first.at, now, first.n+1
	return append([]byte(nil), first.data...)
}
