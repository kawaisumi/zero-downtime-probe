// Package metrics turns single results into totals, seconds and error windows.
package metrics

import (
	"math"
	"slices"
	"sync"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
)

// Recorder collects results. It is safe for concurrent use.
type Recorder struct {
	mu      sync.Mutex
	results []probe.Result
}

// Add stores one result.
func (r *Recorder) Add(res probe.Result) {
	r.mu.Lock()
	r.results = append(r.results, res)
	r.mu.Unlock()
}

// CountBefore returns how many recorded requests were due before offset.
func (r *Recorder) CountBefore(offset time.Duration) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, res := range r.results {
		if res.Offset < offset {
			n++
		}
	}
	return n
}

// Summarize computes statistics for everything recorded so far.
func (r *Recorder) Summarize() Summary {
	r.mu.Lock()
	results := slices.Clone(r.results)
	r.mu.Unlock()
	return summarize(results)
}

// Summary describes a set of results.
type Summary struct {
	Requests int
	Errors   int
	Hidden   int // errors that net/http covered up with a retry
	Latency  Latency
	Causes   []Cause // most frequent first
	Modes    []ModeStats
	Seconds  []Second // one per second, with no gaps
	Windows  []Window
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

func summarize(results []probe.Result) Summary {
	var s Summary
	s.Causes = causes(results)
	s.Requests = len(results)
	s.Latency = latency(results)

	byMode := map[probe.Mode][]probe.Result{}
	bySecond := map[int][]probe.Result{}
	last := -1
	for _, r := range results {
		if r.Class != probe.OK {
			s.Errors++
		}
		if r.Hidden {
			s.Hidden++
		}
		byMode[r.Mode] = append(byMode[r.Mode], r)
		sec := int(r.Offset / time.Second)
		bySecond[sec] = append(bySecond[sec], r)
		last = max(last, sec)
	}

	for _, mode := range []probe.Mode{probe.Keepalive, probe.Fresh} {
		if rs := byMode[mode]; len(rs) > 0 {
			s.Modes = append(s.Modes, ModeStats{mode, len(rs), countErrors(rs), latency(rs).P99})
		}
	}

	var open []probe.Result
	var win Window
	flush := func() {
		if len(open) > 0 {
			win.Errors, win.Causes = len(open), causes(open)
			s.Windows = append(s.Windows, win)
			open = nil
		}
	}
	for i := 0; i <= last; i++ {
		rs := bySecond[i]
		sec := Second{i, len(rs), countErrors(rs), latency(rs).P99}
		s.Seconds = append(s.Seconds, sec)
		if sec.Errors == 0 {
			continue
		}
		if len(open) == 0 || i-win.To > maxGap+1 {
			flush()
			win = Window{From: i}
		}
		win.To = i
		for _, r := range rs {
			if r.Class != probe.OK {
				open = append(open, r)
			}
		}
	}
	flush()
	return s
}

func countErrors(rs []probe.Result) int {
	n := 0
	for _, r := range rs {
		if r.Class != probe.OK {
			n++
		}
	}
	return n
}

func causes(rs []probe.Result) []Cause {
	counts := map[Cause]int{}
	for _, r := range rs {
		if r.Class != probe.OK {
			counts[Cause{Class: r.Class, Detail: r.Detail, Mode: r.Mode}]++
		}
	}
	out := make([]Cause, 0, len(counts))
	for c, n := range counts {
		c.Count = n
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Cause) int {
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		ka, kb := string(a.Class)+a.Detail+string(a.Mode), string(b.Class)+b.Detail+string(b.Mode)
		if ka < kb {
			return -1
		}
		return 1
	})
	return out
}

func latency(rs []probe.Result) Latency {
	var ds []time.Duration
	for _, r := range rs {
		if r.HasLatency() {
			ds = append(ds, r.Latency)
		}
	}
	if len(ds) == 0 {
		return Latency{}
	}
	slices.Sort(ds)
	at := func(p float64) time.Duration {
		return ds[max(0, int(math.Ceil(p*float64(len(ds))))-1)]
	}
	return Latency{Samples: len(ds), P50: at(0.50), P95: at(0.95), P99: at(0.99), Max: ds[len(ds)-1]}
}
