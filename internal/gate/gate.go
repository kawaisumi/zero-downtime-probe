// Package gate decides whether a run meets its limits.
package gate

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/metrics"
)

// Limits are the thresholds. Nil means no limit.
type Limits struct {
	MaxErrorRate    float64 // from 0 to 1, always checked
	MaxP99          *time.Duration
	MaxSecondErrors *int
	MaxSecondP99    *time.Duration
}

// Check is one limit and what was measured.
type Check struct {
	Name, Limit, Actual string
	Pass                bool
}

// Evaluate compares a summary with the limits.
func Evaluate(s metrics.Summary, l Limits) []Check {
	if s.Requests == 0 {
		return []Check{{"requests sent", "at least 1", "0", false}}
	}
	checks := []Check{{"error rate", "≤ " + Percent(l.MaxErrorRate), Percent(s.ErrorRate()), s.ErrorRate() <= l.MaxErrorRate}}
	if l.MaxP99 != nil {
		checks = append(checks, latencyCheck("P99 latency", s.Latency.P99, *l.MaxP99, s.Latency.Samples > 0))
	}
	if l.MaxSecondErrors != nil {
		worst := metrics.Second{}
		for _, sec := range s.Seconds {
			if sec.Errors > worst.Errors {
				worst = sec
			}
		}
		actual := strconv.Itoa(worst.Errors)
		if worst.Errors > 0 {
			actual += fmt.Sprintf(" (at %ds)", worst.Index)
		}
		checks = append(checks, Check{"errors in worst second", fmt.Sprintf("≤ %d", *l.MaxSecondErrors), actual, worst.Errors <= *l.MaxSecondErrors})
	}
	if l.MaxSecondP99 != nil {
		worst := metrics.Second{}
		for _, sec := range s.Seconds {
			if sec.P99 > worst.P99 {
				worst = sec
			}
		}
		c := latencyCheck("P99 in worst second", worst.P99, *l.MaxSecondP99, s.Latency.Samples > 0)
		c.Actual += fmt.Sprintf(" (at %ds)", worst.Index)
		checks = append(checks, c)
	}
	return checks
}

func latencyCheck(name string, actual, limit time.Duration, measured bool) Check {
	c := Check{Name: name, Limit: "≤ " + limit.String(), Actual: Millis(actual), Pass: measured && actual <= limit}
	if !measured {
		c.Actual = "not measured"
	}
	return c
}

// Passed reports whether every check passed.
func Passed(checks []Check) bool {
	for _, c := range checks {
		if !c.Pass {
			return false
		}
	}
	return true
}

// Percent formats a rate without rounding a small failure down to 0%.
func Percent(rate float64) string {
	p := strconv.FormatFloat(rate*100, 'f', 2, 64)
	if rate > 0 && p == "0.00" {
		return "< 0.01%"
	}
	p = strings.TrimRight(strings.TrimRight(p, "0"), ".")
	return p + "%"
}

// Millis formats a latency.
func Millis(d time.Duration) string {
	ms := float64(d) / float64(time.Millisecond)
	if ms < 10 {
		return strconv.FormatFloat(ms, 'f', 1, 64) + "ms"
	}
	return strconv.FormatFloat(ms, 'f', 0, 64) + "ms"
}
