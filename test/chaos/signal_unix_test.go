//go:build unix

package chaos

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Tests in this file must not be parallel: a signal reaches every run in the
// process. Go runs the parallel tests only after these have finished.

func interruptAfter(t *testing.T, d time.Duration, sig syscall.Signal) {
	timer := time.AfterFunc(d, func() { syscall.Kill(os.Getpid(), sig) })
	t.Cleanup(func() { timer.Stop() })
}

func TestInterruptWritesPartialReport(t *testing.T) {
	url := serve(t, ok)
	interruptAfter(t, time.Second, syscall.SIGINT)
	start := time.Now()
	r := zdprobe(t, "--url", url, "--rps", "50", "--duration", "30s")
	r.requireExit(t, 130)
	if time.Since(start) > 3*time.Second {
		t.Error("the interrupt was slow")
	}
	if r.Verdict != "interrupted" || r.Requests < 40 {
		t.Errorf("verdict %s with %d requests, want a partial report", r.Verdict, r.Requests)
	}
}

// The command must get the signal exactly once, along with its children, and
// must get time to clean up.
func TestInterruptReachesTheCommandOnce(t *testing.T) {
	url := serve(t, ok)
	log := filepath.Join(t.TempDir(), "log")
	script := `trap 'echo caught >> "$0"; sleep 0.3; echo cleaned >> "$0"; exit 0' TERM; while :; do sleep 0.05; done`
	interruptAfter(t, time.Second, syscall.SIGTERM)
	r := zdprobe(t, "--url", url, "--rps", "50", "--warmup", "200ms", "--", "sh", "-c", script, log)
	r.requireExit(t, 143)
	got, _ := os.ReadFile(log)
	if string(got) != "caught\ncleaned\n" {
		t.Errorf("command log = %q", got)
	}
}

func TestSecondInterruptKillsTheCommand(t *testing.T) {
	url := serve(t, ok)
	interruptAfter(t, 800*time.Millisecond, syscall.SIGINT)
	interruptAfter(t, 1200*time.Millisecond, syscall.SIGINT)
	start := time.Now()
	r := zdprobe(t, "--url", url, "--warmup", "200ms", "--", "sh", "-c", `trap "" INT; sleep 20; sleep 20`)
	r.requireExit(t, 130)
	if time.Since(start) > 5*time.Second {
		t.Error("the command was not killed")
	}
}

// A daemon that a deploy script leaves behind keeps its output open.
func TestBackgroundChildDoesNotHangTheRun(t *testing.T) {
	url := serve(t, http.HandlerFunc(ok))
	start := time.Now()
	r := zdprobe(t, "--url", url, "--warmup", "200ms", "--cooldown", "200ms", "--", "sh", "-c", "sleep 15 & echo started")
	r.requireExit(t, 0)
	if time.Since(start) > 6*time.Second {
		t.Error("the run waited for the background child")
	}
	if !strings.Contains(r.terminal, "started") {
		t.Error("output is missing")
	}
}

// Deploy scripts start other programs, and those must stop as well.
func TestInterruptReachesGrandchildren(t *testing.T) {
	if tty, err := os.Open("/dev/tty"); err == nil {
		tty.Close()
		t.Skip("with a terminal, the command shares our process group on purpose")
	}
	url := serve(t, ok)
	log := filepath.Join(t.TempDir(), "log")
	inner := `trap 'echo caught >> "$0"; exit 0' TERM; for i in $(seq 100); do sleep 0.05; done`
	interruptAfter(t, time.Second, syscall.SIGTERM)
	r := zdprobe(t, "--url", url, "--warmup", "200ms", "--", "sh", "-c", `sh -c "$1" "$0" & trap : TERM; wait; wait`, log, inner)
	r.requireExit(t, 143)
	if got, _ := os.ReadFile(log); string(got) != "caught\n" {
		t.Errorf("grandchild log = %q", got)
	}
}

// The run is over, but slow requests are still open.
func TestInterruptWhileWaitingForLastRequests(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	interruptAfter(t, 1500*time.Millisecond, syscall.SIGINT)
	start := time.Now()
	r := zdprobe(t, "--url", url, "--rps", "10", "--duration", "500ms", "--timeout", "10s")
	r.requireExit(t, 130)
	if time.Since(start) > 4*time.Second {
		t.Error("the interrupt was ignored")
	}
}

func TestHangupReachesTheCommand(t *testing.T) {
	url := serve(t, ok)
	log := filepath.Join(t.TempDir(), "log")
	interruptAfter(t, time.Second, syscall.SIGHUP)
	r := zdprobe(t, "--url", url, "--warmup", "200ms", "--", "sh", "-c", `trap 'echo caught > "$0"; exit 1' HUP; while :; do sleep 0.05; done`, log)
	r.requireExit(t, 129)
	if got, _ := os.ReadFile(log); string(got) != "caught\n" {
		t.Errorf("command log = %q", got)
	}
}

// A script piped in must run. When it did not, the deploy never happened and
// the run still passed.
func TestCommandReadsStdin(t *testing.T) {
	url := serve(t, ok)
	script := filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(script, []byte("echo deployed; exit 9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(script)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()
	r := zdprobe(t, "--url", url, "--warmup", "200ms", "--cooldown", "0", "--", "sh")
	r.requireExit(t, 3)
	if !strings.Contains(r.terminal, "deployed") {
		t.Error("the script did not run")
	}
}

// Requests that are cut off by Ctrl-C did not fail.
func TestInterruptedRequestsAreNoFailures(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	interruptAfter(t, time.Second, syscall.SIGINT)
	r := zdprobe(t, "--url", url, "--timeout", "5s", "--duration", "30s")
	r.requireExit(t, 130)
	if r.Errors != 0 || r.Requests != 0 {
		t.Errorf("%d requests with %d failures, want none", r.Requests, r.Errors)
	}
}
