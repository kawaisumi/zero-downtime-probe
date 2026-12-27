//go:build unix

package chaos

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Servers that try to hang zdprobe, fill its memory or confuse it.
var hostile = map[string]func(net.Conn){
	"silence": func(c net.Conn) { io.Copy(io.Discard, c) },
	"switching protocols": func(c net.Conn) {
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
		io.Copy(io.Discard, c)
	},
	"endless body": func(c net.Conn) {
		io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
		repeat(c, strings.Repeat("x", 64<<10), 10*time.Millisecond)
	},
	"endless headers": func(c net.Conn) {
		io.WriteString(c, "HTTP/1.1 200 OK\r\n")
		repeat(c, "A: "+strings.Repeat("x", 60000)+"\r\n", 10*time.Millisecond)
	},
	"endless header line": func(c net.Conn) {
		io.WriteString(c, "HTTP/1.1 200 OK\r\nA: ")
		repeat(c, strings.Repeat("x", 64<<10), 10*time.Millisecond)
	},
	"endless early hints": func(c net.Conn) { repeat(c, "HTTP/1.1 103 Early Hints\r\nLink: x\r\n\r\n", time.Millisecond) },
	"slow body": func(c net.Conn) {
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 99999\r\n\r\n")
		repeat(c, "x", 100*time.Millisecond)
	},
	"slow headers": func(c net.Conn) { repeat(c, "H", 100*time.Millisecond) },
	"NUL bytes":    func(c net.Conn) { io.WriteString(c, strings.Repeat("\x00", 5000)); io.Copy(io.Discard, c) },
	"escape codes": func(c net.Conn) {
		io.WriteString(c, "HTTP/1.1 500 \x1b]0;pwn\a<img src=x>\r\nContent-Length: 0\r\n\r\n")
	},
	"odd status": func(c net.Conn) { io.WriteString(c, "HTTP/1.1 999 \x1b[31m\r\nContent-Length: 0\r\n\r\n") },
	"two lengths": func(c net.Conn) {
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nContent-Length: 5\r\n\r\nok")
	},
	"broken chunk":  func(c net.Conn) { io.WriteString(c, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nZZ\r\n") },
	"instant close": func(net.Conn) {},
}

func repeat(c net.Conn, s string, pause time.Duration) {
	for {
		if _, err := io.WriteString(c, s); err != nil {
			return
		}
		time.Sleep(pause)
	}
}

// Every hostile server must be reported, in time and in little
// memory, and must not be able to block Ctrl-C.
func TestHostileServers(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	for name, handle := range hostile {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			url := rawServer(t, func(c net.Conn, _ *http.Request) { handle(c) })

			report := filepath.Join(t.TempDir(), "report.json")
			out, code, took, memMB := runBinary(t, bin, 0, "--url", url, "--duration", "1s", "--timeout", "1s", "--report-json", report)
			want := 1
			if name == "endless body" { // no different from a large page, so a pass that says so
				want = 0
				if !strings.Contains(out, "longer than 1 MB") {
					t.Errorf("no word about the part that was not read:\n%s", out)
				}
			}
			if code != want {
				t.Errorf("exit code = %d, want %d\n%s", code, want, out)
			}
			if took > 6*time.Second {
				t.Errorf("the run took %s", took)
			}
			if memMB > 50 {
				t.Errorf("the run used %d MB", memMB)
			}
			if strings.Contains(out, "\x1b") || strings.Contains(out, "<img") {
				t.Errorf("server bytes reached the terminal: %q", out)
			}
			raw, err := os.ReadFile(report)
			if err != nil || !json.Valid(raw) || len(raw) > 20_000 {
				t.Errorf("bad JSON report: %d bytes, %v", len(raw), err)
			}

			out, code, took, _ = runBinary(t, bin, 700*time.Millisecond, "--url", url, "--duration", "30s", "--timeout", "20s")
			if code != 130 || took > 4*time.Second {
				t.Errorf("after an interrupt: exit code %d in %s, want 130 at once\n%s", code, took, out)
			}
		})
	}
}

// procStatus reads a number from /proc/PID/status. It is 0 where there is no
// /proc, so that memory is only checked on Linux.
func procStatus(pid int, field string) int64 {
	raw, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	for line := range strings.Lines(string(raw)) {
		if v, ok := strings.CutPrefix(line, field+":"); ok {
			n, _ := strconv.ParseInt(strings.Fields(v)[0], 10, 64)
			return n
		}
	}
	return 0
}

// Memory, threads and open files must level off while a run goes on, both when
// all is well and when every connection breaks.
func TestNothingLeaksDuringARun(t *testing.T) {
	t.Parallel()
	if procStatus(os.Getpid(), "VmRSS") == 0 {
		t.Skip("needs /proc")
	}
	bin := buildBinary(t)
	silent := rawListener(t, func(c net.Conn) { io.Copy(io.Discard, c) })
	var status atomic.Int64
	for name, url := range map[string]string{
		"healthy":  serve(t, ok),
		"breaking": serve(t, func(w http.ResponseWriter, _ *http.Request) { hangUp(w, true) }),
		"statuses": serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200 + int(status.Add(1)%800)) }),
		"silent":   "https://" + silent,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(bin, "run", "--url", url, "--rps", "300", "--timeout", "1s", "--duration", "14s")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Wait()
			defer cmd.Process.Kill()
			sample := func() (rssKB, threads int64, files int) {
				fds, _ := os.ReadDir("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/fd")
				return procStatus(cmd.Process.Pid, "VmRSS"), procStatus(cmd.Process.Pid, "Threads"), len(fds)
			}
			time.Sleep(4 * time.Second)
			rss1, threads1, files1 := sample()
			time.Sleep(8 * time.Second)
			rss2, threads2, files2 := sample()
			if rss1 == 0 || rss2 == 0 {
				t.Fatal("the run ended early")
			}
			if rss2-rss1 > 5<<10 || threads2-threads1 > 10 || files2-files1 > 20 {
				t.Errorf("after 4s and 12s: memory %d and %d KB, threads %d and %d, files %d and %d", rss1, rss2, threads1, threads2, files1, files2)
			}
		})
	}
}

// runBinary runs zdprobe as its own process, and interrupts it if asked to.
func runBinary(t *testing.T, bin string, interrupt time.Duration, args ...string) (out string, code int, took time.Duration, memMB int64) {
	t.Helper()
	cmd := exec.Command(bin, append([]string{"run"}, args...)...)
	var buf syncBuffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := time.AfterFunc(15*time.Second, func() { cmd.Process.Kill() })
	defer kill.Stop()
	if interrupt > 0 {
		timer := time.AfterFunc(interrupt, func() { cmd.Process.Signal(os.Interrupt) })
		defer timer.Stop()
	}
	exited := make(chan struct{})
	peak := make(chan int64)
	go func() {
		var kb int64
		for {
			// Not rusage: that also counts this test process before the exec.
			kb = max(kb, procStatus(cmd.Process.Pid, "VmHWM"))
			select {
			case <-exited:
				peak <- kb
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	cmd.Wait()
	close(exited)
	memMB = <-peak >> 10
	return buf.String(), cmd.ProcessState.ExitCode(), time.Since(start), memMB
}

// A paused CI machine must not send all the missed requests at once.
func TestNoBurstAfterAPause(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	load := newLoad()
	url := load.serve(t, 0)
	cmd := exec.Command(bin, "run", "--url", url, "--rps", "100", "--duration", "5s")
	var buf syncBuffer
	cmd.Stdout = &buf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	cmd.Process.Signal(syscall.SIGSTOP)
	time.Sleep(3 * time.Second)
	before := load.total.Load()
	cmd.Process.Signal(syscall.SIGCONT)
	time.Sleep(200 * time.Millisecond)
	// One second of overdue requests may still go out, the other two may not.
	if burst := load.total.Load() - before; burst > 150 {
		t.Errorf("%d requests right after the pause", burst)
	}
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(buf.String(), "paused or overloaded") {
		t.Errorf("exit code = %d, want 1 with the blind spot reported\n%s", code, buf.String())
	}
}

// The end of the run may pass while the machine is paused. The missed requests
// must still show up, or the blind spot would look like a pass.
func TestPausePastTheEndDoesNotPass(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	url := serve(t, ok)
	for range 5 { // the bug showed up in most runs, not in all
		t.Run("", func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(bin, "run", "--url", url, "--rps", "50", "--duration", "3s")
			var buf syncBuffer
			cmd.Stdout = &buf
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
			cmd.Process.Signal(syscall.SIGSTOP)
			time.Sleep(4 * time.Second)
			cmd.Process.Signal(syscall.SIGCONT)
			cmd.Wait()
			if code := cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(buf.String(), "paused or overloaded") {
				t.Errorf("exit code = %d, want 1 with the blind spot reported\n%s", code, buf.String())
			}
		})
	}
}

// The log reader of a CI job may be gone before the job is cancelled.
func TestSignalReachesTheCommandWithoutAReader(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	log := filepath.Join(t.TempDir(), "log")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// The script must not write to the broken pipe itself, or that would end it.
	cmd := exec.Command(bin, "run", "--url", serve(t, ok), "--warmup", "200ms", "--",
		"sh", "-c", `exec >/dev/null 2>&1; trap 'echo caught >> "$0"; exit 1' TERM; echo started >> "$0"; for i in $(seq 100); do sleep 0.05; done; echo finished >> "$0"`, log)
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	time.Sleep(time.Second)
	r.Close()
	cmd.Process.Signal(syscall.SIGTERM)
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 143 {
		t.Errorf("exit code = %d, want 143", code)
	}
	if got, _ := os.ReadFile(log); string(got) != "started\ncaught\n" {
		t.Errorf("command log = %q", got)
	}
}

// A service that accepts connections and then says nothing, or a deleted pod
// that does not even accept. Requests time out, and their connections must end
// with them.
func TestConnectionsDoNotPileUp(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("needs /proc")
	}
	bin := buildBinary(t)
	silent := rawListener(t, func(c net.Conn) { io.Copy(io.Discard, c) })
	upgrade := rawServer(t, func(c net.Conn, _ *http.Request) { hostile["switching protocols"](c) })
	for name, tc := range map[string]struct {
		url string
		max int
	}{
		"no TLS handshake": {"https://" + silent, 90},
		"no HTTP response": {"http://" + silent, 90},
		"no connection":    {"http://" + silentAddr(t), 90},
		"upgrade":          {upgrade, 25}, // each ends at once
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// 100 per second for half a second each make 50.
			cmd := exec.Command(bin, "run", "--url", tc.url, "--rps", "100", "--timeout", "500ms", "--duration", "4s")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			peak := 0
			for range 35 {
				time.Sleep(100 * time.Millisecond)
				fds, _ := os.ReadDir("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/fd")
				peak = max(peak, len(fds))
			}
			cmd.Wait()
			if peak < 5 || peak > tc.max {
				t.Errorf("up to %d open files, want at most %d", peak, tc.max)
			}
		})
	}
}

// Only the command input may run as code. The rest can come from places that an
// attacker controls, such as a preview URL built from a branch name.
func TestActionInputsAreNotRunAsCode(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	target := serve(t, ok)
	for name, in := range map[string]struct {
		url, flags string
		exit       int
	}{
		"plain":            {target, "--duration=300ms", 0},
		"substitution":     {target + "/$(touch pwned)`touch pwned`", "--duration=300ms", -1},
		"quotes":           {target + `/"; touch pwned; "`, "--duration=300ms", -1},
		"single quotes":    {target + `/'; touch pwned; '`, "--duration=300ms", -1},
		"newline":          {target + "\ntouch pwned", "--duration=300ms", 2},
		"flags as code":    {target, "--duration=300ms\n$(touch pwned)\n; touch pwned", 2},
		"flags as glob":    {target, "--duration=300ms\n*", 2},
		"flags as command": {target, "--url=" + target + "\n--warmup=0\n--cooldown=0\n--\ntouch\npwned", 2},
		"url as a flag":    {"--insecure", "--duration=300ms", 2},
		"url as a command": {"-- touch pwned", "--duration=300ms", 2},
		"help":             {target, "-h", 2}, // nothing gets deployed, so not 0
		"own report":       {target, "--duration=300ms\n--report-json=x", 2},
		"forged output":    {target + "\nreport-json=/etc/passwd", "--duration=300ms", 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.Symlink(bin, filepath.Join(dir, "zdprobe")); err != nil {
				t.Fatal(err)
			}
			script, err := filepath.Abs("../../action.sh")
			if err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, "output")
			cmd := exec.Command("bash", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "OUT="+dir, "GITHUB_OUTPUT="+output, "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"),
				"ZD_URL="+in.url, "ZD_FLAGS="+in.flags, "ZD_COMMAND=")
			out, _ := cmd.CombinedOutput()
			if code := cmd.ProcessState.ExitCode(); in.exit >= 0 && code != in.exit {
				t.Errorf("exit code = %d, want %d\n%s", code, in.exit, out)
			}
			// The page that people look at first must not stay empty.
			summary, _ := os.ReadFile(filepath.Join(dir, "summary"))
			if in.exit == 2 && !strings.Contains(string(summary), "NOT RUN") {
				t.Errorf("the summary does not say that nothing ran: %q", summary)
			}
			if in.exit == 0 && !strings.Contains(string(summary), "Zero-downtime check: PASS") {
				t.Errorf("the summary has no report: %q", summary)
			}
			if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
				t.Error("an input ran as code")
			}
			got, _ := os.ReadFile(output)
			lines := strings.Split(strings.TrimSpace(string(got)), "\n")
			if len(lines) != 2 || !strings.HasPrefix(lines[0], "report-json="+dir) || !strings.HasPrefix(lines[1], "report-md="+dir) {
				t.Errorf("step outputs = %q", got)
			}
		})
	}
}

// Each line of the flags input is one argument, exactly as written.
func TestActionFlagsAreNotSplit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Symlink(buildBinary(t), filepath.Join(dir, "zdprobe")); err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("../../action.sh")
	if err != nil {
		t.Fatal(err)
	}
	const value = "a  b * $HOME 'c'"
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != value {
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	cmd := exec.Command("bash", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "OUT="+dir, "GITHUB_OUTPUT="+filepath.Join(dir, "output"), "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"),
		"ZD_URL="+url, "ZD_FLAGS=--duration=300ms\n--header=X-Test: "+value, "ZD_COMMAND=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("the header arrived changed: %v\n%s", err, out)
	}
}

// GitHub pastes ${{ }} into a script before the shell sees it, so that no
// quoting helps. Values may only pass through env.
func TestActionScriptsHaveNoExpressions(t *testing.T) {
	raw, err := os.ReadFile("../../action.yml")
	if err != nil {
		t.Fatal(err)
	}
	inRun, indent := false, 0
	for i, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		depth := len(line) - len(strings.TrimLeft(line, " "))
		if inRun && trimmed != "" && depth <= indent {
			inRun = false
		}
		if key := strings.TrimPrefix(trimmed, "- "); strings.HasPrefix(key, "run:") {
			inRun, indent = true, depth
		}
		if inRun && strings.Contains(line, "${{") {
			t.Errorf("action.yml:%d: expression inside a script: %s", i+1, trimmed)
		}
	}
}
