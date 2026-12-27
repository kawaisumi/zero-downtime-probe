//go:build unix

package chaos

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// alive reads a process id from a file, and reports whether that process runs.
func alive(t *testing.T, pidFile string) bool {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return syscall.Kill(pid, 0) == nil
}

// Cancelling a run inside a run must not leave the deploy running with nobody in
// charge, even when the deploy ignores signals.
func TestCancelledNestedRunStopsTheDeploy(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	url := serve(t, ok)
	for _, signals := range []int{1, 2} {
		t.Run(strconv.Itoa(signals)+" signals", func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "pid")
			run := []string{"run", "--url", url, "--warmup", "200ms", "--"}
			args := append(append(append([]string{}, run...), bin), run...)
			cmd := exec.Command(bin, append(args, "sh", "-c", `trap "" TERM INT; echo $$ > "$0"; for i in $(seq 600); do sleep 0.05; done`, pidFile)...)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // no terminal, as in CI
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Second)
			if !alive(t, pidFile) {
				t.Fatal("the deploy did not start")
			}
			start := time.Now()
			for range signals {
				cmd.Process.Signal(syscall.SIGTERM)
				time.Sleep(300 * time.Millisecond)
			}
			cmd.Wait()
			if code := cmd.ProcessState.ExitCode(); code != 143 {
				t.Errorf("exit code = %d, want 143", code)
			}
			if limit := map[int]time.Duration{1: 11 * time.Second, 2: 4 * time.Second}[signals]; time.Since(start) > limit {
				t.Errorf("it took %s to stop", time.Since(start))
			}
			if alive(t, pidFile) {
				t.Error("the deploy is still running")
			}
		})
	}
}

// fullPipe returns the end of a pipe that nobody reads and that takes no more.
func fullPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	for err == nil {
		// Per write, because filling it can take long on a busy machine.
		w.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		_, err = w.Write(make([]byte, 1))
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}
	return w
}

// The reader of our output is stuck, and the pipe to it is full.
func TestSignalEndsTheRunWithAStuckReader(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	w := fullPipe(t)
	cmd := exec.Command(bin, "run", "--url", serve(t, ok), "--duration", "1m")
	cmd.Stderr = w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	time.Sleep(1500 * time.Millisecond)
	cmd.Process.Signal(syscall.SIGTERM)
	kill := time.AfterFunc(10*time.Second, func() { cmd.Process.Kill() })
	defer kill.Stop()
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 143 {
		t.Errorf("exit code = %d, want 143", code)
	}
}

// This machine runs out of file descriptors before the deploy. That is no reason
// to suspect the service, nor to deploy without a check.
func TestBrokenProberBeforeTheDeploy(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		ok(w, r)
	})
	cmd := exec.Command("sh", "-c", `ulimit -n 12; exec "$0" "$@"`, bin, "run", "--url", url, "--rps", "100", "--warmup", "500ms", "--", "true")
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 4 {
		t.Errorf("exit code = %d, want 4", code)
	}
	if s := string(out); !strings.Contains(s, "the state of the service is unknown") || strings.Contains(s, "--warmup 0") || strings.Contains(s, "already failing") {
		t.Errorf("the service gets the blame:\n%s", s)
	}
}
