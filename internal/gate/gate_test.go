package gate

import (
	"testing"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/metrics"
)

// A latency nobody measured is not a low one.
func TestUnmeasuredLatencyIsNoPass(t *testing.T) {
	limit := time.Second
	for name, l := range map[string]Limits{
		"max-p99":        {MaxErrorRate: 1, MaxP99: &limit},
		"max-second-p99": {MaxErrorRate: 1, MaxSecondP99: &limit},
	} {
		s := metrics.Summary{Requests: 2, Errors: 2, Seconds: []metrics.Second{{Requests: 2, Errors: 2}}}
		if Passed(Evaluate(s, l)) {
			t.Errorf("%s passed without a measurement", name)
		}
		s.Latency.Samples = 1
		if !Passed(Evaluate(s, l)) {
			t.Errorf("%s failed with a measurement", name)
		}
	}
}
