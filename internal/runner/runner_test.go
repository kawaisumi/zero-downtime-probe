package runner

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
)

// Whoever reads our output may be stuck. The line about the first failure must
// then hold up neither the requests nor the signals.
func TestStuckOutputDoesNotHoldUpTheRun(t *testing.T) {
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()
	expect, err := probe.ParseStatusSet("2xx")
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	defer close(release)
	signals := make(chan os.Signal, 1)
	time.AfterFunc(time.Second, func() { signals <- syscall.SIGTERM })
	out := make(chan Outcome, 1)
	go func() {
		out <- Run(Options{
			Probe:    probe.Config{URL: s.URL, Method: "GET", RPS: 50, Timeout: time.Second, Mode: probe.Mixed, Connections: 1, Expect: expect},
			Duration: time.Minute,
			Signals:  signals,
			Logf: func(format string, _ ...any) {
				if strings.HasPrefix(format, "first failure") {
					<-release
				}
			},
		})
	}()
	select {
	case o := <-out:
		if o.Summary.Requests < 40 || o.Interrupted == nil {
			t.Errorf("%d requests, interrupted by %v; want about 50 and SIGTERM", o.Summary.Requests, o.Interrupted)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run is stuck")
	}
}
