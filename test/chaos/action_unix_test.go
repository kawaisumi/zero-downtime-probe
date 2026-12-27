//go:build unix

package chaos

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// action prepares action.sh with bin as zdprobe. summary reads the job's summary.
func action(t *testing.T, bin, url, flags, command string) (cmd *exec.Cmd, summary func() string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink(bin, filepath.Join(dir, "zdprobe")); err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("../../action.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("bash", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "OUT="+dir, "GITHUB_OUTPUT="+filepath.Join(dir, "output"), "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"),
		"ZD_URL="+url, "ZD_FLAGS="+flags, "ZD_COMMAND="+command)
	return cmd, func() string {
		raw, _ := os.ReadFile(filepath.Join(dir, "summary"))
		return string(raw)
	}
}

// GitHub signals only the outermost process of a step when a job is cancelled.
func TestCancelledActionStopsTheDeploy(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	url := serve(t, ok)
	for _, c := range []struct {
		sig  syscall.Signal
		exit int
	}{{syscall.SIGINT, 130}, {syscall.SIGTERM, 143}} {
		t.Run(c.sig.String(), func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "pid")
			cmd, summary := action(t, bin, url, "--warmup=300ms", `echo $$ > '`+pidFile+`'; for i in $(seq 600); do sleep 0.05; done`)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			kill := time.AfterFunc(20*time.Second, func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
			defer kill.Stop()
			time.Sleep(2 * time.Second)
			if !alive(t, pidFile) {
				t.Fatal("the deploy did not start")
			}
			cmd.Process.Signal(c.sig)
			cmd.Wait()
			if code := cmd.ProcessState.ExitCode(); code != c.exit {
				t.Errorf("exit code = %d, want %d", code, c.exit)
			}
			if alive(t, pidFile) {
				t.Error("the deploy is still running")
			}
			if s := summary(); !strings.Contains(s, "INTERRUPTED") {
				t.Errorf("no partial report in the summary: %q", s)
			}
		})
	}
}

// Whoever reads that nothing ran will deploy again. So it must be true.
func TestActionWithoutAReport(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		stub    string // in place of zdprobe
		exit    int
		summary string
	}{
		"wrong flags":                {"exit 2", 2, "NOT RUN"},
		"nothing done, no error":     {"exit 0", 2, "NOT RUN"},
		"report could not be filled": {`for d in "$(dirname "$0")"/run.*; do touch "$d/report.md"; done; exit 2`, 2, "NO REPORT"},
		"the same after a pass":      {`for d in "$(dirname "$0")"/run.*; do touch "$d/report.md"; done; exit 0`, 1, "NO REPORT"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stub := filepath.Join(t.TempDir(), "stub")
			if err := os.WriteFile(stub, []byte("#!/bin/sh\n"+c.stub+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd, summary := action(t, stub, "http://127.0.0.1:1", "", "")
			out, _ := cmd.CombinedOutput()
			if code := cmd.ProcessState.ExitCode(); code != c.exit {
				t.Errorf("exit code = %d, want %d\n%s", code, c.exit, out)
			}
			if s := summary(); !strings.Contains(s, c.summary) {
				t.Errorf("summary = %q, want %s", s, c.summary)
			}
		})
	}
}

// Deploy scripts clean their working directory, reports included.
func TestReportsSurviveTheDeploy(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	url := serve(t, ok)
	for name, script := range map[string]string{
		"directory moved": `mv "$0" "$0.old"`,
		"files deleted":   `rm "$0"/*`,
		"file replaced":   `echo x > "$0/new"; mv "$0/new" "$0/r.json"; rm "$0/r.md"`,
		"no way back":     `mv "$0" "$0.old"; touch "$0"`,
		"left alone":      `true`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "reports")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			out, code, _, _ := runBinary(t, bin, 0, "--url", url, "--warmup", "200ms", "--cooldown", "200ms",
				"--report-md", dir+"/r.md", "--report-json", dir+"/r.json", "--", "sh", "-c", script, dir)
			if name == "no way back" {
				if code != 2 || strings.Count(out, "cannot write the") != 2 || strings.Contains(out, dir) {
					t.Errorf("exit code = %d, want 2 and two errors without the path\n%s", code, out)
				}
				return
			}
			if code != 0 || strings.Contains(out, "written again") != (name != "left alone") {
				t.Errorf("exit code = %d\n%s", code, out)
			}
			js, _ := os.ReadFile(dir + "/r.json")
			md, _ := os.ReadFile(dir + "/r.md")
			if !strings.Contains(string(js), `"verdict": "pass"`) || !strings.Contains(string(md), "PASS") {
				t.Errorf("reports: %q and %q", js, md)
			}
		})
	}
}

// The run is over, and only the terminal report cannot be written.
func TestSignalEndsAStuckFinalReport(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	w.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	for {
		if _, err := w.Write(make([]byte, 1)); err != nil {
			break
		}
	}
	js := filepath.Join(t.TempDir(), "r.json")
	cmd := exec.Command(bin, "run", "--url", serve(t, ok), "--duration", "500ms", "--report-json", js)
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	time.Sleep(2 * time.Second)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal("it did not get stuck, so this proves nothing")
	}
	kill := time.AfterFunc(5*time.Second, func() { cmd.Process.Kill() })
	defer kill.Stop()
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 143 {
		t.Errorf("exit code = %d, want 143", code)
	}
	if raw, _ := os.ReadFile(js); !strings.Contains(string(raw), `"verdict": "pass"`) {
		t.Errorf("the file report is missing: %q", raw)
	}
}

// A proxy would hide connection failures. Go never uses one for localhost, so this
// needs another name, and its own process, because Go reads the settings only once.
func TestProxySettingsAreIgnored(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	proxy := serve(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	cmd := exec.Command(buildBinary(t), "run", "--url", "http://service.invalid/", "--duration", "300ms")
	cmd.Env = append(os.Environ(), "HTTP_PROXY="+proxy, "http_proxy="+proxy, "NO_PROXY=", "no_proxy=")
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 1 || hits.Load() != 0 {
		t.Errorf("exit code = %d with %d requests to the proxy\n%s", code, hits.Load(), out)
	}
}

func TestHostHeaderIsSent(t *testing.T) {
	t.Parallel()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "shop.example" {
			w.WriteHeader(http.StatusMisdirectedRequest)
		}
	})
	zdprobe(t, "--url", url, "--duration", "300ms", "--header", "Host: shop.example").requireExit(t, 0)
	zdprobe(t, "--url", url, "--duration", "300ms").requireExit(t, 1)
}
