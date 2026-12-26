//go:build unix

package runner

import (
	"net/http"
	"net/http/httptest"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
)

// A command that ignores the signal is killed when its time is up.
func TestStubbornCommandIsKilled(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer s.Close()
	expect, _ := probe.ParseStatusSet("2xx")
	signals := make(chan os.Signal, 1)
	time.AfterFunc(500*time.Millisecond, func() { signals <- syscall.SIGTERM })
	start := time.Now()
	o := Run(Options{
		Probe:     probe.Config{URL: s.URL, Method: "GET", RPS: 20, Timeout: time.Second, Mode: probe.Mixed, Connections: 1, Expect: expect},
		Command:   []string{"sh", "-c", `trap "" TERM; for i in $(seq 200); do sleep 0.05; done`},
		Signals:   signals,
		KillAfter: time.Second,
		Logf:      t.Logf,
	})
	if took := time.Since(start); took < 1400*time.Millisecond || took > 5*time.Second || !o.Command.KilledByTimeout {
		t.Errorf("ended after %s, killed: %v; want it killed after 1.5s", took, o.Command.KilledByTimeout)
	}
}
