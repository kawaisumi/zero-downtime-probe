// Package probe sends requests at a fixed rate and classifies how each ends.
package probe

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config describes the traffic to send.
type Config struct {
	URL         string
	Method      string
	Header      http.Header
	UserAgent   string
	RPS         float64
	Timeout     time.Duration
	Mode        Mode
	Connections int // long-lived connections to rotate through
	Insecure    bool
	Expect      StatusSet
	// Length, when set, ends the schedule: nothing is due at or after it.
	Length time.Duration
}

// StatusSet is the set of status codes that count as success.
type StatusSet []statusRange

type statusRange struct{ lo, hi int }

// ParseStatusSet reads a list such as "2xx,304".
func ParseStatusSet(s string) (StatusSet, error) {
	var set StatusSet
	for _, part := range strings.Split(s, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if len(part) == 3 && part[1:] == "xx" && part[0] >= '1' && part[0] <= '5' {
			lo := int(part[0]-'0') * 100
			set = append(set, statusRange{lo, lo + 99})
			continue
		}
		code, err := strconv.Atoi(part)
		if err != nil || code < 100 || code > 599 {
			return nil, errors.New("want status codes or classes, such as 2xx,304")
		}
		set = append(set, statusRange{code, code})
	}
	return set, nil
}

// Match reports whether code is in the set.
func (s StatusSet) Match(code int) bool {
	for _, r := range s {
		if code >= r.lo && code <= r.hi {
			return true
		}
	}
	return false
}

// offset is when request n is due.
func (c Config) offset(n int) time.Duration {
	return time.Duration(float64(n) * float64(time.Second) / c.RPS)
}

// DueBefore returns how many requests are due before d.
func (c Config) DueBefore(d time.Duration) int {
	n := 0
	for c.offset(n) < d {
		n++
	}
	return n
}

// MaxInFlight is the most requests that may ever be open at once, so that a
// service in trouble is not buried under waiting connections.
const MaxInFlight = 2000

// maxLate is how far a request may fall behind before it is skipped.
const maxLate = time.Second

// maxOpen is how many requests may be open at once. Each request ends within
// Timeout, so RPS x Timeout is always enough unless this machine itself falls
// behind. The rest is headroom for that.
func (c Config) maxOpen() int {
	return min(int(math.Ceil(c.RPS*c.Timeout.Seconds()*1.5))+10, MaxInFlight)
}

// Run sends requests until stop is done, then waits for those in flight.
// Cancelling abort drops the requests in flight without recording them.
// record may be called from many goroutines at once.
func Run(stop, abort context.Context, cfg Config, start time.Time, record func(Result)) {
	c := newClient(cfg)
	defer c.close()
	schedule(stop, abort, cfg, start, record, c.do)
}

func schedule(stop, abort context.Context, cfg Config, start time.Time, record func(Result), send func(context.Context, Mode) Result) {
	slots := make(chan struct{}, cfg.maxOpen())
	var wg sync.WaitGroup
	defer wg.Wait()
	timer := time.NewTimer(0)
	defer timer.Stop()
	<-timer.C

	var end time.Time // when stop was seen
	for n := 0; ; n++ {
		// Times come from the start, not from the last tick, so delays do not add up.
		offset := cfg.offset(n)
		if cfg.Length > 0 && offset >= cfg.Length {
			return
		}
		due := start.Add(offset)
		if end.IsZero() {
			timer.Reset(time.Until(due))
			select {
			case <-stop.Done():
			case <-abort.Done():
			case <-timer.C:
			}
			if stop.Err() != nil {
				end = time.Now()
			}
		}
		if abort.Err() != nil {
			return
		}
		// Requests that were due before the end still count. If this process was
		// paused until after the end, leaving them out would hide a blind spot.
		if !end.IsZero() && !due.Before(end) {
			return
		}

		mode := cfg.Mode
		if mode == Mixed {
			mode = Keepalive
			if n%2 == 1 {
				mode = Fresh
			}
		}

		// After a pause, sending everything that is overdue would hit the service
		// with a burst.
		if time.Since(due) > maxLate {
			record(Result{Offset: offset, Mode: mode, Class: Dropped, Detail: "this machine was paused or overloaded"})
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			record(Result{Offset: offset, Mode: mode, Class: Dropped, Detail: "too many requests in flight"})
			continue
		}
		wg.Go(func() {
			defer func() { <-slots }()
			res := send(abort, mode)
			if abort.Err() != nil {
				return
			}
			res.Offset = offset
			res.Latency = time.Since(due)
			record(res)
		})
	}
}
