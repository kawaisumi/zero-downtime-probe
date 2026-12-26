package metrics

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
)

func at(sec float64, class probe.Class, latency time.Duration) probe.Result {
	return probe.Result{Offset: time.Duration(sec * float64(time.Second)), Class: class, Latency: latency, Mode: probe.Fresh}
}

func summarizeAll(rs []probe.Result) Summary {
	var rec Recorder
	for _, r := range rs {
		rec.Add(r)
	}
	return rec.Summarize()
}

// One hour at 500 requests per second.
func TestLongRunsFitInMemory(t *testing.T) {
	const n = 1_800_000
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var rec Recorder
	for i := range n {
		class := probe.OK
		if i%3 == 0 {
			class = probe.ConnReset
		}
		rec.Add(at(float64(i)/500, class, time.Millisecond))
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if mb := (after.HeapAlloc - before.HeapAlloc) >> 20; mb > 20 {
		t.Errorf("%d results take %d MB", n, mb)
	}
	if s := rec.Summarize(); s.Requests != n || s.Errors != n/3 {
		t.Errorf("lost results: %d requests, %d errors", s.Requests, s.Errors)
	}
}

// A server that keeps changing its status code, for 10 minutes at 1000 rps.
func TestChangingErrorsFitInMemory(t *testing.T) {
	const n = 600_000
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var rec Recorder
	for i := range n {
		r := at(float64(i)/1000, probe.HTTP5xx, time.Millisecond)
		r.Detail = fmt.Sprintf("HTTP %d", 100+i%900)
		rec.Add(r)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if mb := (after.HeapAlloc - before.HeapAlloc) >> 20; mb > 10 {
		t.Errorf("%d results take %d MB", n, mb)
	}
	s := rec.Summarize()
	total := 0
	for _, c := range s.Causes {
		total += c.Count
	}
	if s.Errors != n || total != n {
		t.Errorf("%d errors, and %d in the causes, want %d", s.Errors, total, n)
	}
}

func TestWindowsBridgeOneCleanSecond(t *testing.T) {
	var rs []probe.Result
	for s := range 12 {
		class := probe.OK
		if s == 2 || s == 4 || s == 7 {
			class = probe.ConnReset
		}
		rs = append(rs, at(float64(s), class, time.Millisecond))
	}
	w := summarizeAll(rs).Windows
	if len(w) != 2 || w[0].From != 2 || w[0].To != 4 || w[1].From != 7 || w[1].To != 7 {
		t.Errorf("windows = %+v, want 2–4 and 7–7", w)
	}
}

func TestPercentilesUseNearestRank(t *testing.T) {
	var rs []probe.Result
	for i := 1; i <= 100; i++ {
		rs = append(rs, at(0, probe.OK, time.Duration(i)*time.Millisecond))
	}
	l := summarizeAll(rs).Latency
	if l.P50 != 50*time.Millisecond || l.P99 != 99*time.Millisecond || l.Max != 100*time.Millisecond {
		t.Errorf("latency = %+v", l)
	}
}

func TestFastFailuresDoNotImproveLatency(t *testing.T) {
	s := summarizeAll([]probe.Result{at(0, probe.OK, time.Second), at(0, probe.TCPDialErr, time.Microsecond)})
	if s.Latency.Samples != 1 || s.Latency.P50 != time.Second {
		t.Errorf("latency = %+v, want only the successful request", s.Latency)
	}
}
