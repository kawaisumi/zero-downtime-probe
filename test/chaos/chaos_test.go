// Package chaos runs the whole CLI against servers that break in known ways.
package chaos

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/kawaisumi/zero-downtime-probe/internal/cli"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m, goleak.Cleanup(func(code int) {
		if binDir != "" {
			os.RemoveAll(binDir)
		}
		os.Exit(code)
	}))
}

var binDir string

// binary builds zdprobe once, for tests that need a process of its own.
var binary = sync.OnceValues(func() (string, error) {
	var err error
	if binDir, err = os.MkdirTemp("", "zdprobe-test"); err != nil {
		return "", err
	}
	bin := filepath.Join(binDir, "zdprobe")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/zdprobe").CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return bin, nil
})

func buildBinary(t *testing.T) string {
	t.Helper()
	bin, err := binary()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

type cause struct {
	Class  string `json:"class"`
	Detail string `json:"detail"`
	Mode   string `json:"connection_mode"`
	Count  int    `json:"count"`
}

type result struct {
	exit          int
	markdown      string
	terminal      string
	stderr        string
	Verdict       string `json:"verdict"`
	Requests      int    `json:"requests"`
	Errors        int    `json:"errors"`
	HiddenRetries int    `json:"hidden_retries"`
	Command       *struct {
		ExitCode *int    `json:"exit_code"`
		Started  bool    `json:"started"`
		EndS     float64 `json:"end_s"`
	} `json:"command"`
	Hints    []string `json:"hints"`
	FailingS int      `json:"failing_seconds"`
	Warnings []struct {
		Code string `json:"code"`
	} `json:"warnings"`
	Causes  []cause `json:"causes"`
	Windows []struct {
		StartS int `json:"start_s"`
		EndS   int `json:"end_s"`
		Errors int `json:"errors"`
	} `json:"error_windows"`
}

// syncBuffer is written to by zdprobe and by the wrapped command at once. For
// real runs these are files, and the kernel takes care of it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func zdprobe(t *testing.T, args ...string) result {
	t.Helper()
	dir := t.TempDir()
	js, md := filepath.Join(dir, "r.json"), filepath.Join(dir, "r.md")
	var stdout, stderr syncBuffer
	args = append([]string{"run", "--report-json", js, "--report-md", md}, args...)
	res := result{exit: cli.Main(args, &stdout, &stderr)}
	res.terminal, res.stderr = stdout.String(), stderr.String()
	raw, err := os.ReadFile(js)
	if err != nil {
		t.Fatalf("no JSON report: %v\n%s", err, res.stderr)
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	mdBytes, _ := os.ReadFile(md)
	res.markdown = string(mdBytes)
	return res
}

func (r result) requireExit(t *testing.T, want int) {
	t.Helper()
	if r.exit != want {
		t.Fatalf("exit code = %d, want %d\n%s\n%s", r.exit, want, r.terminal, r.stderr)
	}
}

func (r result) requireOnly(t *testing.T, class string) {
	t.Helper()
	if len(r.Causes) == 0 {
		t.Fatalf("no failures, want %s\n%s", class, r.terminal)
	}
	for _, c := range r.Causes {
		if c.Class != class {
			t.Fatalf("got %s (%s), want only %s", c.Class, c.Detail, class)
		}
	}
}

// codes lists the warnings that programs see, without slow_requests: on a busy machine, any run can have
// a slow request, and is then right to say so.
func (r result) codes() string {
	var out []string
	for _, w := range r.Warnings {
		if w.Code != "slow_requests" {
			out = append(out, w.Code)
		}
	}
	return strings.Join(out, " ")
}

func TestCodesLeaveOutSlowRequests(t *testing.T) {
	var r result
	if err := json.Unmarshal([]byte(`{"warnings":[{"code":"slow_requests"},{"code":"long_answers"}]}`), &r); err != nil {
		t.Fatal(err)
	}
	if got := r.codes(); got != "long_answers" {
		t.Errorf("codes: %q", got)
	}
}

// drops works out how often the server must have dropped a request. A retry usually
// gets a new connection and works, so the failure is hidden. When the machine is
// slow, more connections pile up, and the retry can meet another old one. That is one
// visible failure and two drops. And net/http does not retry on a new connection,
// which a server that knows clients by their port can take for an old one, because
// ports come back. That is one visible failure and one drop.
func (r result) drops() int {
	retried, once := 0, 0
	for _, c := range r.Causes {
		switch {
		case strings.Contains(c.Detail, "then retried"):
			retried += c.Count
		case c.Class == "CONN_RESET_OR_EOF":
			once += c.Count
		}
	}
	return r.HiddenRetries + 2*(retried-r.HiddenRetries) + once
}

func TestDropsAreWorkedOut(t *testing.T) {
	const reset, again = "CONN_RESET_OR_EOF", "reused connection dropped, then retried by net/http"
	for _, c := range []struct {
		hidden, want int
		causes       []cause
	}{
		{0, 0, nil},
		{5, 5, []cause{{Class: reset, Detail: again, Count: 5}}},
		{72, 112, []cause{{Class: reset, Detail: again, Count: 92}}},
		{91, 138, []cause{{Class: reset, Detail: again, Count: 113}, {Class: reset, Detail: "EOF", Count: 3}}},
		{0, 0, []cause{{Class: "TIMEOUT", Count: 3}}},
	} {
		if got := (result{HiddenRetries: c.hidden, Causes: c.causes}).drops(); got != c.want {
			t.Errorf("%+v: %d drops, want %d", c.causes, got, c.want)
		}
	}
}

// requireDrops checks that the report accounts for every request that the server
// dropped on a reused connection.
func (r result) requireDrops(t *testing.T, drops int) {
	t.Helper()
	if r.drops() != drops || drops > 0 && r.HiddenRetries == 0 {
		t.Errorf("the server dropped %d, but the report has %d failures of which %d hidden\n%s", drops, r.Errors, r.HiddenRetries, r.terminal)
	}
}

func ok(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func hangUp(w http.ResponseWriter, reset bool) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		panic(err)
	}
	if tcp, ok := conn.(*net.TCPConn); ok && reset {
		tcp.SetLinger(0)
	}
	conn.Close()
}

// service stands in for a Kubernetes Service: it forwards each new connection
// to whichever backend is current, and leaves the open ones where they are.
type service struct {
	ln      net.Listener
	backend atomic.Pointer[string]
	wg      sync.WaitGroup
}

func newService(t *testing.T, backend string) *service {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &service{ln: ln}
	s.backend.Store(&backend)
	s.wg.Go(func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Go(func() { s.forward(client) })
		}
	})
	t.Cleanup(func() { ln.Close(); s.wg.Wait() })
	return s
}

func (s *service) forward(client net.Conn) {
	defer client.Close()
	server, err := net.Dial("tcp", *s.backend.Load())
	if err != nil {
		return
	}
	defer server.Close()
	done := make(chan struct{})
	go func() {
		io.Copy(server, client)
		server.(*net.TCPConn).CloseWrite()
		close(done)
	}()
	io.Copy(client, server)
	client.Close()
	<-done
}

func (s *service) url() string { return "http://" + s.ln.Addr().String() }

func TestSmoothRollPasses(t *testing.T) {
	t.Parallel()
	var draining atomic.Bool
	oldPod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if draining.Load() {
			w.Header().Set("Connection", "close")
		}
		ok(w, r)
	}))
	defer oldPod.Close()
	newPod := httptest.NewServer(http.HandlerFunc(ok))
	defer newPod.Close()

	svc := newService(t, oldPod.Listener.Addr().String())
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
		time.Sleep(time.Second)
		addr := newPod.Listener.Addr().String()
		svc.backend.Store(&addr)
		draining.Store(true)
		time.Sleep(time.Second)
		oldPod.Config.Close()
	})
	r := zdprobe(t, "--url", svc.url(), "--rps", "100", "--duration", "3s")
	r.requireExit(t, 0)
	if r.Requests < 290 {
		t.Errorf("only %d requests, want about 300", r.Requests)
	}
}

// The reason this tool exists. The server drops a reused connection as a
// request arrives, and net/http resends it to a healthy backend. Every request
// looks fine to an ordinary Go client.
func TestHiddenRetryIsCaught(t *testing.T) {
	t.Parallel()
	for _, reset := range []bool{false, true} {
		var seen sync.Map
		var drops atomic.Int64
		url := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if _, reused := seen.LoadOrStore(r.RemoteAddr, true); reused {
				drops.Add(1)
				hangUp(w, reset)
				return
			}
			ok(w, r)
		})
		r := zdprobe(t, "--url", url, "--rps", "50", "--duration", "2s", "--connection-mode", "keepalive")
		r.requireExit(t, 1)
		r.requireOnly(t, "CONN_RESET_OR_EOF")
		r.requireDrops(t, int(drops.Load()))
		if !strings.Contains(r.markdown, "were hidden") {
			t.Error("the Markdown report does not explain hidden retries")
		}
	}
}

// An idle timeout on the server is not downtime, because the client notices the
// closed connection before it sends anything.
//
// Not parallel: on a busy machine a request can really be sent just as the
// server closes, and that is an error.
func TestIdleCloseIsNotAnError(t *testing.T) {
	for _, tls := range []bool{false, true} {
		s := httptest.NewUnstartedServer(http.HandlerFunc(ok))
		s.Config.IdleTimeout = 50 * time.Millisecond
		if tls {
			s.StartTLS()
		} else {
			s.Start()
		}
		r := zdprobe(t, "--url", s.URL, "--insecure", "--rps", "8", "--connections", "1", "--duration", "2s", "--connection-mode", "keepalive")
		s.Close()
		r.requireExit(t, 0)
	}
}

func TestCutMidRequest(t *testing.T) {
	t.Parallel()
	var n atomic.Int64
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1)%10 == 0 {
			hangUp(w, true)
			return
		}
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--rps", "50", "--duration", "2s")
	r.requireExit(t, 1)
	r.requireOnly(t, "CONN_RESET_OR_EOF")
}

func TestCutMidBody(t *testing.T) {
	t.Parallel()
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		hangUp(w, false)
	})
	r := zdprobe(t, "--url", url, "--rps", "20", "--duration", "1s")
	r.requireExit(t, 1)
	r.requireOnly(t, "CONN_RESET_OR_EOF")
}

func TestOutageWindowIsLocated(t *testing.T) {
	t.Parallel()
	start := time.Now()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if e := time.Since(start); e > 2*time.Second && e < 4*time.Second {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--rps", "50", "--duration", "6s")
	r.requireExit(t, 1)
	r.requireOnly(t, "HTTP_5XX")
	// The server's clock starts a little before the probe's, so the outage may
	// begin in the last moments of second 1.
	if len(r.Windows) != 1 || r.Windows[0].StartS < 1 || r.Windows[0].StartS > 2 || r.Windows[0].EndS != 4 {
		t.Fatalf("windows = %+v, want one from 2s to 4s", r.Windows)
	}
	if r.Errors < 95 || r.Errors > 105 {
		t.Errorf("%d errors, want about 100", r.Errors)
	}
}

func TestSlowResponsesFailP99(t *testing.T) {
	t.Parallel()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--rps", "20", "--duration", "2s", "--max-p99", "300ms")
	r.requireExit(t, 1)
	if r.Errors != 0 {
		t.Errorf("%d errors, want none: slow is not failed", r.Errors)
	}
}

// A short stall disappears in the P99 of a long run.
func TestWorstSecondP99CatchesASpike(t *testing.T) {
	t.Parallel()
	start := time.Now()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if e := time.Since(start); e > 2*time.Second && e < 2050*time.Millisecond {
			time.Sleep(400 * time.Millisecond)
		}
		ok(w, r)
	})
	args := []string{"--url", url, "--rps", "50", "--duration", "6s", "--max-p99", "300ms"}
	r := zdprobe(t, append(args, "--max-second-p99", "300ms")...)
	r.requireExit(t, 1)
	if !strings.Contains(r.terminal, "pass  P99 latency") || !strings.Contains(r.terminal, "FAIL  P99 in worst second") {
		t.Errorf("want only the worst-second limit to fail:\n%s", r.terminal)
	}
}

// Hung requests must not slow down the ones after them.
func TestHangDoesNotSlowTheSchedule(t *testing.T) {
	t.Parallel()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	r := zdprobe(t, "--url", url, "--rps", "100", "--duration", "2s", "--timeout", "1s")
	r.requireExit(t, 1)
	r.requireOnly(t, "TIMEOUT")
	if r.Requests < 195 || r.Requests > 201 {
		t.Errorf("%d requests, want about 200", r.Requests)
	}
}

// A deleted pod leaves an address that nobody answers for.
func TestConnectTimeoutSaysSo(t *testing.T) {
	t.Parallel()
	r := zdprobe(t, "--url", "http://"+silentAddr(t), "--rps", "10", "--duration", "500ms", "--timeout", "300ms")
	r.requireExit(t, 1)
	r.requireOnly(t, "TIMEOUT")
	if r.Causes[0].Detail != "while connecting" {
		t.Errorf("detail = %q", r.Causes[0].Detail)
	}
}

func TestOtherClasses(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "http://" + ln.Addr().String()
	ln.Close()

	garbage, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer garbage.Close()
	go func() {
		for {
			c, err := garbage.Accept()
			if err != nil {
				return
			}
			c.Read(make([]byte, 4096))
			io.WriteString(c, "\x1b[31m| @everyone <script>\r\n\r\n")
			c.Close()
		}
	}()
	selfSigned := httptest.NewTLSServer(http.HandlerFunc(ok))
	defer selfSigned.Close()

	cases := []struct{ class, url string }{
		{"TCP_DIAL_ERR", refused},
		{"DNS_ERR", "http://does-not-exist.invalid"},
		{"TLS_ERR", selfSigned.URL},
		{"PROTOCOL_ERR", "http://" + garbage.Addr().String()},
		{"ASSERTION_FAIL", serve(t, http.NotFound)},
		{"ASSERTION_FAIL", serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/login", http.StatusFound) })},
	}
	for _, c := range cases {
		r := zdprobe(t, "--url", c.url, "--rps", "20", "--duration", "500ms")
		r.requireExit(t, 1)
		r.requireOnly(t, c.class)
		if strings.ContainsAny(r.terminal+r.markdown, "\x1b") || strings.Contains(r.markdown, "<script>") {
			t.Errorf("%s: server bytes reached a report", c.class)
		}
	}
}

func TestPostIsNotRetriedSoItFailsDirectly(t *testing.T) {
	t.Parallel()
	var seen sync.Map
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if _, reused := seen.LoadOrStore(r.RemoteAddr, true); reused {
			hangUp(w, false)
			return
		}
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--method", "POST", "--rps", "50", "--duration", "1s", "--connection-mode", "keepalive")
	r.requireExit(t, 1)
	r.requireOnly(t, "CONN_RESET_OR_EOF")
	if r.HiddenRetries != 0 {
		t.Errorf("%d hidden retries, want 0", r.HiddenRetries)
	}
}

func needShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a Unix shell")
	}
}

func TestWrappedCommand(t *testing.T) {
	t.Parallel()
	needShell(t)
	url := serve(t, ok)
	common := []string{"--url", url, "--rps", "50", "--warmup", "300ms", "--cooldown", "300ms", "--"}

	r := zdprobe(t, append(common, "sh", "-c", "sleep 0.5; echo deployed")...)
	r.requireExit(t, 0)
	if !strings.Contains(r.terminal, "deployed") || r.Requests < 50 {
		t.Errorf("command output or cooldown is missing (%d requests):\n%s", r.Requests, r.terminal)
	}

	r = zdprobe(t, append(common, "sh", "-c", "exit 7")...)
	r.requireExit(t, 3)
	if r.Command.ExitCode == nil || *r.Command.ExitCode != 7 {
		t.Errorf("the report lost the command's exit code: %+v", r.Command)
	}
	if r.Requests == 0 {
		t.Error("the report has no results from before the failure")
	}
}

func TestSecretsStayOutOfReports(t *testing.T) {
	t.Parallel()
	needShell(t)
	url := serve(t, http.NotFound)
	target := strings.Replace(url, "http://", "http://user:hunter2@", 1) + "/path?token=hunter2"
	r := zdprobe(t, "--url", target, "--header", "X-Key: hunter2", "--rps", "20", "--warmup", "0", "--cooldown", "0", "--", "sh", "-c", "sleep 0.3 # hunter2")
	r.requireExit(t, 1)
	noSecret := func(r result) {
		t.Helper()
		if strings.Contains(r.terminal+r.markdown+r.stderr, "hunter2") {
			t.Errorf("a secret leaked:\n%s\n%s\n%s", r.stderr, r.terminal, r.markdown)
		}
	}
	noSecret(r)
	if !strings.Contains(r.markdown, "/path") {
		t.Error("the path should be kept")
	}

	// The lines on stderr differ with a warmup, healthy or not.
	for healthy, want := range map[bool]int{true: 0, false: 4} {
		url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			if !healthy {
				w.WriteHeader(500)
			}
		})
		target := strings.Replace(url, "http://", "http://user:hunter2@", 1) + "/?token=hunter2"
		r := zdprobe(t, "--url", target, "--header", "X-Key: hunter2", "--warmup", "300ms", "--cooldown", "300ms", "--", "sh", "-c", "true # hunter2")
		r.requireExit(t, want)
		if !strings.Contains(r.stderr, "checking the service for 300ms") {
			t.Errorf("no line at the start:\n%s", r.stderr)
		}
		noSecret(r)
	}
}

func TestUnhealthyServiceBlocksTheDeploy(t *testing.T) {
	t.Parallel()
	needShell(t)
	marker := filepath.Join(t.TempDir(), "deployed")
	url := serve(t, http.NotFound)
	r := zdprobe(t, "--url", url, "--rps", "20", "--warmup", "500ms", "--", "touch", marker)
	r.requireExit(t, 4)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the deploy ran although the service was down")
	}
}
