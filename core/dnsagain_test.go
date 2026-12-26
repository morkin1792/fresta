package core

import (
	"encoding/binary"
	"testing"
	"time"
)

// What is not confirmed is repeated in time, the oldest first, and what is confirmed is not.
func TestDNSAgain(t *testing.T) {
	segment := func(cmd byte, ts, sn, una uint32, data string) []byte {
		p := make([]byte, kcpHead, kcpHead+len(data))
		p[4] = cmd
		binary.LittleEndian.PutUint32(p[kcpTS:], ts)
		binary.LittleEndian.PutUint32(p[kcpSN:], sn)
		binary.LittleEndian.PutUint32(p[kcpUna:], una)
		binary.LittleEndian.PutUint32(p[20:], uint32(len(data)))
		return append(p, data...)
	}
	number := func(p []byte) int {
		if p == nil {
			return -1
		}
		return int(binary.LittleEndian.Uint32(p[kcpSN:]))
	}
	a, now := &dnsAgain{}, time.Now()
	a.in(segment(kcpAck, 0, 7, 0, ""), now) // before anything was sent
	a.out(append(segment(kcpPush, 1000, 0, 0, "zero"), segment(kcpPush, 1000, 1, 0, "one")...), now)
	a.out(segment(kcpPush, 1000, 2, 0, "two"), now)
	a.out(segment(kcpAck, 1000, 9, 0, ""), now) // a confirmation is not data
	if p := a.next(now.Add(100 * time.Millisecond)); p != nil {
		t.Fatalf("%d is repeated too early", number(p))
	}
	a.in(segment(kcpAck, 1000, 0, 0, ""), now.Add(100*time.Millisecond))
	now = now.Add(400 * time.Millisecond)
	p := a.next(now)
	if number(p) != 1 || string(p[kcpHead:]) != "one" || binary.LittleEndian.Uint32(p[kcpTS:]) != 1400 {
		t.Fatalf("got %d: %q", number(p), p)
	}
	if n := number(a.next(now)); n != 2 {
		t.Fatalf("then %d", n)
	}
	if n := number(a.next(now)); n != -1 {
		t.Fatalf("%d is repeated twice at once", n)
	}
	a.in(segment(kcpPush, 0, 0, 2, "data that confirms all before 2"), now)
	tries := 0
	for range 100 {
		now = now.Add(2 * time.Second)
		if p := a.next(now); p != nil {
			if tries++; number(p) != 2 {
				t.Fatalf("%d is repeated after it was confirmed", number(p))
			}
		}
	}
	if tries == 0 || tries > dnsAgainMost {
		t.Fatalf("%d tries", tries)
	}
	long := segment(kcpPush, 0, 3, 0, "cut off")
	binary.LittleEndian.PutUint32(long[20:], 1<<32-1)
	a.in(long, now)
	a.out(long[:10], now)
}

// A piece that later ones overtook was lost and is repeated at once; one that is only slow
// is not, and what KCP repeats by itself is told from what is new.
func TestDNSLost(t *testing.T) {
	segment := func(cmd byte, ts, sn uint32) []byte {
		p := make([]byte, kcpHead)
		p[4] = cmd
		binary.LittleEndian.PutUint32(p[kcpTS:], ts)
		binary.LittleEndian.PutUint32(p[kcpSN:], sn)
		return p
	}
	number := func(p []byte) int {
		if p == nil {
			return -1
		}
		return int(binary.LittleEndian.Uint32(p[kcpSN:]))
	}
	start := time.Now()
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	a := &dnsAgain{}
	for i := range 5 {
		a.out(segment(kcpPush, uint32(1000+50*i), uint32(i)), at(50*i))
	}
	a.in(segment(kcpAck, 1050, 1), at(300))
	if n := number(a.lost(at(300))); n != -1 {
		t.Fatalf("%d counts as lost when the next one overtook it by 50 ms", n)
	}
	a.in(segment(kcpAck, 1100, 2), at(310))
	p := a.lost(at(340))
	if number(p) != 0 || number(a.lost(at(340))) != -1 {
		t.Fatalf("got %d, not the one that is missing, once", number(p))
	}
	if confirmed, sent := a.known(segment(kcpPush, 2000, 1)); !confirmed || !sent {
		t.Fatal("a confirmed one goes out again")
	}
	if confirmed, sent := a.known(segment(kcpPush, 2000, 0)); confirmed || !sent {
		t.Fatal("one under way is not known")
	}
	if _, sent := a.known(segment(kcpPush, 2000, 9)); sent {
		t.Fatal("a new one is held back")
	}
	if _, sent := a.known(segment(kcpAck, 2000, 9)); sent {
		t.Fatal("a confirmation is held back")
	}
	if _, sent := a.known(nil); sent {
		t.Fatal("nothing is known")
	}
	// The first copy comes after all: it was slow, overtaken by 100 ms.
	a.in(segment(kcpAck, 1000, 0), at(400))
	a.out(segment(kcpPush, 1500, 5), at(500))
	a.out(segment(kcpPush, 1590, 6), at(590))
	a.in(segment(kcpAck, 1590, 6), at(800))
	for n := 0; n != -1; {
		if n = number(a.lost(at(900))); n == 5 {
			t.Fatal("has not learnt that others overtake by 100 ms here")
		}
	}
	// A confirmation of all before a number far away must not take long.
	far := segment(kcpAck, 0, 0)
	binary.LittleEndian.PutUint32(far[kcpUna:], 1<<31-1)
	a.in(far, at(1000))
}
