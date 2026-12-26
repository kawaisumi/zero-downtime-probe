package chaos

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/cli"
)

// rawServer answers each connection with handle, for replies that net/http
// refuses to send.
func rawServer(t *testing.T, handle func(net.Conn, *http.Request)) string {
	t.Helper()
	return "http://" + rawListener(t, func(c net.Conn) {
		if req, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
			handle(c, req)
		}
	})
}

// rawListener calls handle for each connection, and returns its address.
func rawListener(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				handle(c)
			}()
		}
	}()
	return ln.Addr().String()
}

// After a 101, net/http hands over a raw connection that ignores the context.
func TestSwitchingProtocolsDoesNotHang(t *testing.T) {
	t.Parallel()
	url := rawServer(t, func(c net.Conn, _ *http.Request) {
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
		c.Read(make([]byte, 1)) // until the client hangs up
	})
	start := time.Now()
	r := zdprobe(t, "--url", url, "--rps", "20", "--duration", "1s")
	r.requireExit(t, 1)
	r.requireOnly(t, "ASSERTION_FAIL")
	if time.Since(start) > 5*time.Second {
		t.Error("the run was slow to end")
	}
}

// Very short requests must not slip below any size limit in the retry detection.
func TestHiddenRetryIsCaughtForShortRequests(t *testing.T) {
	t.Parallel()
	for _, useTLS := range []bool{false, true} {
		drop := func(w http.ResponseWriter, r *http.Request) { hangUp(w, false) }
		conns := make(chan struct{}, 1000)
		s := httptest.NewUnstartedServer(nil)
		seen := newSeen()
		s.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if seen(r.RemoteAddr) {
				conns <- struct{}{}
				drop(w, r)
				return
			}
			ok(w, r)
		})
		if useTLS {
			s.StartTLS()
		} else {
			s.Start()
		}
		r := zdprobe(t, "--url", s.URL, "--insecure", "--header", "User-Agent: x", "--rps", "50", "--duration", "1s", "--connection-mode", "keepalive")
		s.Close()
		r.requireExit(t, 1)
		if r.Errors != len(conns) || r.HiddenRetries != r.Errors {
			t.Errorf("tls=%v: server dropped %d, report has %d failures of which %d hidden", useTLS, len(conns), r.Errors, r.HiddenRetries)
		}
	}
}

// A retry that fails as well is visible to everyone, so it is not hidden.
func TestFailedRetryIsNotCalledHidden(t *testing.T) {
	t.Parallel()
	seen := newSeen()
	first := newSeen()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if seen(r.RemoteAddr) {
			hangUp(w, false)
			return
		}
		if first("any") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--connections", "1", "--rps", "10", "--duration", "300ms", "--connection-mode", "keepalive")
	r.requireExit(t, 1)
	if r.HiddenRetries != 0 {
		t.Errorf("%d hidden retries, want 0", r.HiddenRetries)
	}
}

// newSeen returns a function that says whether it was called with a key before.
func newSeen() func(string) bool {
	ch := make(chan map[string]bool, 1)
	ch <- map[string]bool{}
	return func(key string) bool {
		m := <-ch
		defer func() { ch <- m }()
		old := m[key]
		m[key] = true
		return old
	}
}

// The server knows the request's secrets and can send any bytes it likes. None
// of them may reach a report, whatever error they cause.
func TestServerTextNeverReachesReports(t *testing.T) {
	t.Parallel()
	const evil = "%s see www.evil.example/fix &#64;someone "
	replies := []string{
		"HTTP/1.1 200 OK\r\nforcibly closed " + evil + "\r\n\r\n",
		"HTTP/1.1 200 OK\r\nhttp: server closed idle connection " + evil + "\r\n\r\n",
		"HTTP/1.1 " + evil + "\r\n\r\n",
		"connection was aborted " + evil + "\r\n\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length: " + evil + "\r\n\r\n",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: " + evil + "\r\n\r\n",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" + evil + "\r\n",
		"HTTP/1.1 500 " + evil + "\r\nContent-Length: 0\r\n\r\n",
	}
	for _, reply := range replies {
		url := rawServer(t, func(c net.Conn, r *http.Request) {
			fmt.Fprintf(c, reply, r.Header.Get("Authorization")+r.URL.RawQuery)
		})
		r := zdprobe(t, "--url", url+"/?t=HUNTER3", "--header", "Authorization: Bearer HUNTER2", "--rps", "20", "--duration", "300ms")
		all := r.terminal + r.stderr + r.markdown + fmt.Sprint(r.Causes, r.Hints)
		for _, bad := range []string{"HUNTER", "evil.example", "someone"} {
			if strings.Contains(all, bad) {
				t.Errorf("%q reached a report after the reply %q:\n%s", bad, reply, r.terminal)
			}
		}
	}
}

func TestCertificateTextNeverReachesReports(t *testing.T) {
	t.Parallel()
	s := httptest.NewUnstartedServer(http.HandlerFunc(ok))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{evilCert(t)}}
	s.StartTLS()
	defer s.Close()
	// By name, because the error for an IP address does not list the names.
	url := strings.Replace(s.URL, "127.0.0.1", "localhost", 1)
	r := zdprobe(t, "--url", url, "--rps", "20", "--duration", "300ms")
	r.requireExit(t, 1)
	r.requireOnly(t, "TLS_ERR")
	if strings.Contains(r.terminal+r.markdown, "evil") {
		t.Errorf("certificate text reached a report:\n%s", r.terminal)
	}
}

// Typing mistakes put secrets in odd places, and CI logs are often public.
func TestUsageErrorsDoNotEchoValues(t *testing.T) {
	t.Parallel()
	u := "https://user:HUNTER2@example.com/"
	for _, args := range [][]string{
		{u},
		{"run", u},
		{"--url", u},
		{"run", "--url", u, "--duration", "HUNTER2"},
		{"run", "--url", u, "--connections", "HUNTER2"},
		{"run", "--url", u, "HUNTER2"},
		{"run", "--url", "HUNTER2"},
		{"run", "--url", "https://u:HUNTER2@h\x01/"},
		{"run", "--header", "Authorization Bearer HUNTER2"},
		{"run", "--header", "Authorization:", "Bearer", "HUNTER2"},
		{"run", "--header Authorization: Bearer HUNTER2"},
		{"run", "--header", "--url=" + u},
		{"run", "--header", "a for flag -rps: HUNTER2"},
		{"run", "--url", u, "--rps", "HUNTER2"},
		{"run", "--url", u, "--insecure=HUNTER2"},
		{"run", "--url", u, "--max-error-rate", "HUNTER2"},
		{"run", "--url", u, "--expect-status", "HUNTER2"},
		{"run", "--url", u, "--connection-mode", "HUNTER2"},
		{"run", "--url", u, "--method", "HUNTER2 x"},
		{"run", "--url", u, "--report-md", "/no/such/dir/HUNTER2"},
		{"run", "--url", u, "--", "TOKEN=HUNTER2", "./deploy.sh"},
	} {
		var stdout, stderr syncBuffer
		if code := cli.Main(args, &stdout, &stderr); code != cli.ExitUsage {
			t.Errorf("%q: exit code = %d, want 2", args, code)
		}
		if strings.Contains(stdout.String()+stderr.String(), "HUNTER2") {
			t.Errorf("%q leaked: %s", args, stderr.String())
		}
	}
}

// Requests that hang must block the deploy, even when --timeout is longer than
// --warmup and the hang has not turned into a failure yet.
func TestHangingServiceBlocksTheDeploy(t *testing.T) {
	t.Parallel()
	needShell(t)
	seen := make(chan struct{}, 3)
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- struct{}{}:
			ok(w, r)
		default:
			<-r.Context().Done()
		}
	})
	marker := filepath.Join(t.TempDir(), "deployed")
	r := zdprobe(t, "--url", url, "--rps", "20", "--warmup", "500ms", "--timeout", "2s", "--", "touch", marker)
	r.requireExit(t, 4)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the deploy ran although requests were hanging")
	}
}

func TestStallWithoutLatencyLimitIsPointedOut(t *testing.T) {
	t.Parallel()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(600 * time.Millisecond)
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--rps", "10", "--duration", "300ms")
	r.requireExit(t, 0)
	if !strings.Contains(r.terminal, "no latency limit is set") {
		t.Errorf("no hint about the slow requests:\n%s", r.terminal)
	}
}

func TestReportsMustBeDifferentFiles(t *testing.T) {
	t.Parallel()
	f := filepath.Join(t.TempDir(), "report")
	var stdout, stderr syncBuffer
	args := []string{"run", "--url", "http://127.0.0.1:1", "--duration", "100ms", "--report-md", f, "--report-json", f}
	if code := cli.Main(args, &stdout, &stderr); code != cli.ExitUsage {
		t.Errorf("exit code = %d, want 2", code)
	}
}
