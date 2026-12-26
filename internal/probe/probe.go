// Package probe sends requests at a fixed rate and classifies how each ends.
package probe

import (
	"context"
	"fmt"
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
			return nil, fmt.Errorf("%q is not a status code or a class such as 2xx", part)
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

// Run sends requests until stop is done, then waits for those in flight.
// Cancelling abort drops the requests in flight without recording them.
// record may be called from many goroutines at once.
func Run(stop, abort context.Context, cfg Config, start time.Time, record func(Result)) {
	c := newClient(cfg)
	defer c.close()

	// Each request ends within Timeout, so RPS x Timeout slots are always enough
	// unless this machine itself falls behind. The rest is headroom for that.
	limit := int(math.Ceil(cfg.RPS*cfg.Timeout.Seconds()*1.5)) + 10
	slots := make(chan struct{}, limit)
	interval := float64(time.Second) / cfg.RPS

	var wg sync.WaitGroup
	defer wg.Wait()
	timer := time.NewTimer(0)
	defer timer.Stop()
	<-timer.C

	for n := 0; ; n++ {
		// Times come from the start, not from the last tick, so delays do not add up.
		offset := time.Duration(float64(n) * interval)
		due := start.Add(offset)
		timer.Reset(time.Until(due))
		select {
		case <-stop.Done():
			return
		case <-abort.Done():
			return
		case <-timer.C:
		}
		if stop.Err() != nil {
			return
		}

		mode := cfg.Mode
		if mode == Mixed {
			mode = Keepalive
			if n%2 == 1 {
				mode = Fresh
			}
		}

		select {
		case slots <- struct{}{}:
		default:
			record(Result{Offset: offset, Mode: mode, Class: Dropped, Detail: "too many requests in flight"})
			continue
		}
		wg.Go(func() {
			defer func() { <-slots }()
			res := c.do(abort, mode)
			if abort.Err() != nil {
				return
			}
			res.Offset = offset
			res.Latency = time.Since(due)
			record(res)
		})
	}
}
