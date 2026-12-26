package metrics

import (
	"testing"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
)

func at(sec float64, class probe.Class, latency time.Duration) probe.Result {
	return probe.Result{Offset: time.Duration(sec * float64(time.Second)), Class: class, Latency: latency, Mode: probe.Fresh}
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
	w := summarize(rs).Windows
	if len(w) != 2 || w[0].From != 2 || w[0].To != 4 || w[1].From != 7 || w[1].To != 7 {
		t.Errorf("windows = %+v, want 2–4 and 7–7", w)
	}
}

func TestPercentilesUseNearestRank(t *testing.T) {
	var rs []probe.Result
	for i := 1; i <= 100; i++ {
		rs = append(rs, at(0, probe.OK, time.Duration(i)*time.Millisecond))
	}
	l := summarize(rs).Latency
	if l.P50 != 50*time.Millisecond || l.P99 != 99*time.Millisecond || l.Max != 100*time.Millisecond {
		t.Errorf("latency = %+v", l)
	}
}

func TestFastFailuresDoNotImproveLatency(t *testing.T) {
	s := summarize([]probe.Result{at(0, probe.OK, time.Second), at(0, probe.TCPDialErr, time.Microsecond)})
	if s.Latency.Samples != 1 || s.Latency.P50 != time.Second {
		t.Errorf("latency = %+v, want only the successful request", s.Latency)
	}
}
