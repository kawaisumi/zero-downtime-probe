// Package metrics turns single results into totals, seconds and error windows.
package metrics

import (
	"cmp"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
)

// Recorder collects results. It is safe for concurrent use.
//
// It keeps counts per second and 4 bytes of latency per request, not the
// results themselves, so that even hours at the highest rate fit in memory.
type Recorder struct {
	mu      sync.Mutex
	seconds []second // by index
}

type second struct {
	modes  [2]modeCount // keepalive, fresh
	causes map[Cause]int
	hidden int
	races  int
	cut    int
	reused int
}

type modeCount struct {
	requests, errors int
	latencies        []uint32 // microseconds
}

func modeIndex(m probe.Mode) int {
	if m == probe.Fresh {
		return 1
	}
	return 0
}

// maxCausesPerSecond keeps a server that answers with ever-changing status codes
// from filling the memory. Beyond it, only the class is kept.
const maxCausesPerSecond = 8

// Add stores one result.
func (r *Recorder) Add(res probe.Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for int(res.Offset/time.Second) >= len(r.seconds) {
		r.seconds = append(r.seconds, second{})
	}
	sec := &r.seconds[res.Offset/time.Second]
	mode := &sec.modes[modeIndex(res.Mode)]
	mode.requests++
	if res.CloseRace {
		sec.races++
	}
	if res.CutShort {
		sec.cut++
	}
	if res.Reused {
		sec.reused++
	}
	if res.HasLatency() {
		mode.latencies = append(mode.latencies, uint32(min(res.Latency.Microseconds(), math.MaxUint32)))
	}
	if res.Class == probe.OK {
		return
	}
	mode.errors++
	if sec.causes == nil {
		sec.causes = map[Cause]int{}
	}
	cause := Cause{Class: res.Class, Detail: res.Detail, Mode: res.Mode}
	if _, known := sec.causes[cause]; !known && len(sec.causes) >= maxCausesPerSecond {
		cause.Detail = "other"
	}
	sec.causes[cause]++
	if res.Hidden {
		sec.hidden++
	}
}

// Summary describes a set of results.
type Summary struct {
	Requests int
	Errors   int
	Hidden   int // errors that net/http covered up with a retry
	// CloseRaces counts requests that met a connection the server had closed before
	// they can have reached it. They worked on the second attempt and are no errors.
	CloseRaces int
	CutShort   int // answers of which only the first part was read
	Reused     int // requests on a connection that was used before
	Latency    Latency
	Causes     []Cause // most frequent first
	Modes      []ModeStats
	Seconds    []Second // one per second, with no gaps
	Windows    []Window
}

// OnlyDropped reports whether every failure happened on this machine, so that
// nothing speaks against the service.
func (s Summary) OnlyDropped() bool {
	return s.Errors > 0 && !slices.ContainsFunc(s.Causes, func(c Cause) bool { return c.Class != probe.Dropped })
}

// ErrorRate is the share of failed requests, from 0 to 1.
func (s Summary) ErrorRate() float64 {
	if s.Requests == 0 {
		return 0
	}
	return float64(s.Errors) / float64(s.Requests)
}

// Latency holds nearest-rank percentiles.
type Latency struct {
	Samples            int
	P50, P95, P99, Max time.Duration
}

// Cause is one kind of failure.
type Cause struct {
	Class  probe.Class
	Detail string
	Mode   probe.Mode
	Count  int
}

// ModeStats is the total for one connection mode.
type ModeStats struct {
	Mode             probe.Mode
	Requests, Errors int
	P99              time.Duration
}

// Second covers requests due in [Index, Index+1) seconds.
type Second struct {
	Index            int
	Requests, Errors int
	Dropped          int // errors that say nothing about the service
	P99              time.Duration
}

// Window is a stretch of seconds with errors. Both ends are inclusive.
type Window struct {
	From, To int
	Errors   int
	Causes   []Cause
}

// maxGap is how many clean seconds may sit inside one window. A rolling update
// replaces pods one by one, and one clean second does not make two incidents.
const maxGap = 1

// Summarize computes statistics for everything recorded so far.
func (r *Recorder) Summarize() Summary {
	r.mu.Lock()
	defer r.mu.Unlock()

	var s Summary
	var byMode [2]modeCount
	total := map[Cause]int{}
	open := map[Cause]int{} // causes in the window being built
	var win Window
	closeWindow := func() {
		if len(open) > 0 {
			win.Causes = sortCauses(open)
			s.Windows = append(s.Windows, win)
			open = map[Cause]int{}
		}
	}

	for i, sec := range r.seconds {
		out := Second{Index: i}
		var latencies []uint32
		for m, c := range sec.modes {
			out.Requests += c.requests
			out.Errors += c.errors
			latencies = append(latencies, c.latencies...)
			byMode[m].requests += c.requests
			byMode[m].errors += c.errors
			byMode[m].latencies = append(byMode[m].latencies, c.latencies...)
		}
		out.P99 = percentiles(latencies).P99
		for c, n := range sec.causes {
			if c.Class == probe.Dropped {
				out.Dropped += n
			}
		}
		s.Seconds = append(s.Seconds, out)
		s.Requests += out.Requests
		s.Errors += out.Errors
		s.Hidden += sec.hidden
		s.CloseRaces += sec.races
		s.CutShort += sec.cut
		s.Reused += sec.reused
		if out.Errors == 0 {
			continue
		}
		if len(open) == 0 || i-win.To > maxGap+1 {
			closeWindow()
			win = Window{From: i}
		}
		win.To = i
		win.Errors += out.Errors
		for c, n := range sec.causes {
			open[c] += n
			total[c] += n
		}
	}
	closeWindow()

	s.Causes = sortCauses(total)
	for m, mode := range []probe.Mode{probe.Keepalive, probe.Fresh} {
		if c := byMode[m]; c.requests > 0 {
			s.Modes = append(s.Modes, ModeStats{mode, c.requests, c.errors, percentiles(c.latencies).P99})
		}
	}
	s.Latency = percentiles(append(byMode[0].latencies, byMode[1].latencies...))
	return s
}

func sortCauses(counts map[Cause]int) []Cause {
	out := make([]Cause, 0, len(counts))
	for c, n := range counts {
		c.Count = n
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Cause) int {
		return cmp.Or(b.Count-a.Count, cmp.Compare(a.Class, b.Class), cmp.Compare(a.Detail, b.Detail), cmp.Compare(a.Mode, b.Mode))
	})
	return out
}

// percentiles sorts us in place.
func percentiles(us []uint32) Latency {
	if len(us) == 0 {
		return Latency{}
	}
	slices.Sort(us)
	at := func(p float64) time.Duration {
		return time.Duration(us[max(0, int(math.Ceil(p*float64(len(us))))-1)]) * time.Microsecond
	}
	return Latency{Samples: len(us), P50: at(0.50), P95: at(0.95), P99: at(0.99), Max: at(1)}
}
