package core

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Speed is the result of a speed test of the tunnel itself: the client and the
// server exchange data directly, so no outside site is involved.
type Speed struct {
	DownMbps, UpMbps float64
	PingMs           int
}

// serveSpeed is the server's side of the flows a client opens to the server
// itself: "version", and for the speed test "ping", "down:<bytes, 0 for
// endless>" and "up:<window in ms>". "files:" is "down:" that may use files at once.
func serveSpeed(st net.Conn, what string) {
	_ = st.SetDeadline(time.Now().Add(speedLimit + 30*time.Second))
	what, arg, _ := strings.Cut(what, ":")
	switch what {
	case "version":
		_, _ = st.Write([]byte(strconv.Itoa(Version)))
		finish(st)
	case "ping": // echo single bytes
		var b [1]byte
		for {
			if _, err := io.ReadFull(st, b[:]); err != nil {
				return
			}
			if _, err := st.Write(b[:]); err != nil {
				return
			}
		}
	case "down", "files": // send the amount asked for, or until the client stops listening
		left, _ := strconv.Atoi(arg)
		endless := left == 0
		if m, ok := st.(*metered); ok && what == "files" {
			if f, ok := m.Conn.(*fileFlow); ok {
				f.sent = fileAfter
			}
		}
		buf := make([]byte, 32<<10)
		_, _ = rand.Read(buf)
		for endless || left > 0 {
			n := len(buf)
			if !endless {
				n = min(n, left)
			}
			if _, err := st.Write(buf[:n]); err != nil {
				return
			}
			left -= n
		}
		finish(st)
	case "up": // measure what arrives, then report the best rate and the total
		ms, _ := strconv.Atoi(arg)
		best, steady := rates(st, time.Duration(min(max(ms, 500), 10000))*time.Millisecond)
		var out [16]byte
		binary.BigEndian.PutUint64(out[:], uint64(best))
		binary.BigEndian.PutUint64(out[8:], uint64(steady))
		_ = st.SetDeadline(time.Now().Add(30 * time.Second))
		_, _ = st.Write(out[:])
		finish(st)
	}
}

const speedFiles = "files:"

// finish ends our direction and waits for the other end to close, so the last
// bytes written are delivered before the stream goes away.
func finish(st net.Conn) {
	closeWrite(st)
	_ = st.SetReadDeadline(time.Now().Add(30 * time.Second))
	_, _ = io.Copy(io.Discard, st)
}

// speedLimit bounds each direction of a speed test over messages.
const speedLimit = 90 * time.Second

// speedBytes bounds the data each direction of a timed speed test moves. The
// test runs by itself after connecting, and on a fast line six seconds of it
// would cost a phone's data plan over 100 MB. Below about 40 Mbps the time runs
// out first.
const speedBytes = 32 << 20

// rates reads r to its end and returns two rates in bytes per second. best is
// the highest rate sustained over any stretch of the given length, which leaves
// out the ramp-up of a steady flow. steady is the rate from the first data to
// the last, which leaves out the wait before a bursty flow's first delivery.
func rates(r io.Reader, window time.Duration) (best, steady float64) {
	type sample struct {
		at    time.Time
		total int64
	}
	samples := []sample{{time.Now(), 0}}
	buf := make([]byte, 32<<10)
	var total, first int64
	var firstAt, lastAt time.Time
	for {
		n, err := r.Read(buf)
		now := time.Now()
		if n > 0 {
			if total == 0 {
				first, firstAt = int64(n), now
			}
			total += int64(n)
			lastAt = now
		}
		samples = append(samples, sample{now, total})
		// Drop samples older than the window, keeping one at or beyond its edge.
		for len(samples) > 2 && now.Sub(samples[1].at) >= window {
			samples = samples[1:]
		}
		if span := now.Sub(samples[0].at); span >= window {
			best = max(best, float64(total-samples[0].total)/span.Seconds())
		}
		if err != nil {
			break
		}
	}
	if span := lastAt.Sub(firstAt).Seconds(); span > 0 {
		steady = float64(total-first) / span
	}
	if best == 0 {
		best = steady // shorter than one window
	}
	return best, steady
}

// SpeedTest measures the tunnel: round-trip delay, then download, then upload.
// On a call, data flows steadily, so each direction runs for a few seconds and
// the best sustained rate counts. Over messages, data arrives in bursts, so a
// fixed amount is sent and timed from its first arrival to its last. Either way
// it takes 15 to 30 seconds. files says whether the files beside a call may be used too,
// if there are any: for a test that the user asked for, as each costs an upload.
func (c *Client) SpeedTest(ctx context.Context, files bool) (Speed, error) {
	mode, _ := c.mode.Load().(Mode)
	const span = 6 * time.Second // call mode: how long each direction runs
	amount := 0                  // message modes: bytes sent each way
	switch mode {
	case ModeFiles:
		amount = 4 << 20
	case ModeText:
		amount = 640 << 10
	}
	var res Speed

	// Delay: the best of three echoes on one flow.
	st, err := c.Dial("speed", "ping")
	if err != nil {
		return res, err
	}
	best := time.Duration(0)
	for i := 0; i < 3; i++ {
		_ = st.SetDeadline(time.Now().Add(20 * time.Second))
		start := time.Now()
		var b [1]byte
		_, err := st.Write(b[:])
		if err == nil {
			_, err = io.ReadFull(st, b[:])
		}
		if err != nil {
			st.Close()
			return res, errors.New("the server did not answer the speed test")
		}
		if d := time.Since(start); best == 0 || d < best {
			best = d
		}
	}
	st.Close()
	res.PingMs = int(best.Milliseconds())

	// Download.
	down, limit := "down:", span
	if files && mode == ModeCall && c.files.Load() != nil {
		down, limit = speedFiles, 2*span // they take a while to get going
	}
	if st, err = c.Dial("speed", down+strconv.Itoa(amount)); err != nil {
		return res, err
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if amount != 0 {
		limit = speedLimit
	}
	_ = st.SetDeadline(time.Now().Add(limit))
	peak, steady := rates(io.LimitReader(st, speedBytes), span/2)
	st.Close()
	res.DownMbps = peak * 8 / 1e6
	if amount != 0 {
		res.DownMbps = steady * 8 / 1e6
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}

	// Upload: the server measures what arrives and reports it.
	if st, err = c.Dial("speed", "up:"+strconv.FormatInt((span/2).Milliseconds(), 10)); err != nil {
		return res, err
	}
	defer st.Close()
	buf := make([]byte, 32<<10)
	_, _ = rand.Read(buf)
	left := amount
	if amount == 0 {
		left = speedBytes
	}
	if amount == 0 {
		limit = span
	}
	_ = st.SetWriteDeadline(time.Now().Add(limit))
	for ; left > 0; left -= len(buf) {
		if _, err := st.Write(buf[:min(len(buf), left)]); err != nil {
			break
		}
	}
	_ = st.SetWriteDeadline(time.Time{})
	closeWrite(st)
	_ = st.SetReadDeadline(time.Now().Add(speedLimit))
	var got [16]byte
	if _, err := io.ReadFull(st, got[:]); err != nil {
		return res, errors.New("the upload test did not finish")
	}
	res.UpMbps = float64(binary.BigEndian.Uint64(got[:])) * 8 / 1e6
	if amount != 0 {
		res.UpMbps = float64(binary.BigEndian.Uint64(got[8:])) * 8 / 1e6
	}
	return res, nil
}

// checkVersion asks the server for its version and, if it differs from this
// build's, reports through OnState("notice", ...) which side to update:
// "update-server" or "update-client". A server too old to answer needs updating.
func (c *Client) checkVersion() {
	st, err := c.Dial("speed", "version")
	if err != nil {
		return
	}
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(30 * time.Second))
	b, err := io.ReadAll(io.LimitReader(st, 16))
	if err != nil {
		return // a dropped or silent flow says nothing about versions
	}
	server, _ := strconv.Atoi(string(b))
	switch {
	case server < Version:
		c.state("notice", "update-server")
	case server > Version:
		c.state("notice", "update-client")
	}
}
