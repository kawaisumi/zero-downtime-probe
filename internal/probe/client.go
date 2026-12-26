package probe

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"
)

// Mode is how a request gets its connection.
type Mode string

const (
	Keepalive Mode = "keepalive"
	Fresh     Mode = "fresh"
	Mixed     Mode = "mixed"
)

// client sends single requests and says how each one ended.
type client struct {
	cfg       Config
	keepalive []*http.Transport
	fresh     *http.Transport
	next      atomic.Uint64
}

func newClient(cfg Config) *client {
	c := &client{cfg: cfg, fresh: newTransport(cfg, true)}
	// One transport per long-lived connection. A single transport would reuse
	// one connection for everything, and so would watch only one pod.
	for range cfg.Connections {
		c.keepalive = append(c.keepalive, newTransport(cfg, false))
	}
	return c
}

func newTransport(cfg Config, fresh bool) *http.Transport {
	dialer := &net.Dialer{}
	// HTTP/1.1 only. HTTP/2 may lawfully replay requests after GOAWAY, which
	// would need different rules from the ones in trace.hiddenDisconnect.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Transport{
		// Proxy stays nil on purpose: a proxy would hide connection failures.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &trackedConn{Conn: conn}, nil
		},
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: cfg.Insecure}, //nolint:gosec // opt-in flag
		Protocols:           protocols,
		DisableKeepAlives:   fresh,
		DisableCompression:  true,
		MaxIdleConnsPerHost: 1,
		// The default of 10 MB per response is too much for a small CI runner.
		MaxResponseHeaderBytes: 256 << 10,
	}
}

func (c *client) close() {
	for _, t := range append(c.keepalive, c.fresh) {
		t.CloseIdleConnections()
	}
}

func (c *client) transport(mode Mode) *http.Transport {
	if mode == Fresh {
		return c.fresh
	}
	return c.keepalive[c.next.Add(1)%uint64(len(c.keepalive))]
}

// do sends one request. The caller fills in the timing of the Result.
func (c *client) do(ctx context.Context, mode Mode) Result {
	res := Result{Mode: mode}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	tr := &trace{}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, tr.hooks()), c.cfg.Method, c.cfg.URL, nil)
	if err != nil {
		res.Class, res.Detail = ProtocolErr, "cannot build request"
		return res
	}
	req.Header = c.cfg.Header.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	if host := req.Header.Get("Host"); host != "" {
		req.Host = host
		req.Header.Del("Host")
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", c.cfg.UserAgent)
	}

	// RoundTrip, not http.Client: redirects must not be followed, because the
	// target of a redirect is not the service under test.
	resp, err := c.transport(mode).RoundTrip(req)
	if err == nil {
		res.Status = resp.StatusCode
		// Read the whole body: a pod killed mid-response breaks here.
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// This check comes first, because after a hidden retry err is usually nil.
	if tr.hiddenDisconnect() {
		res.Class, res.Detail, res.Retried = ConnReset, "reused connection dropped, then retried by net/http", true
		return res
	}
	if err != nil {
		res.Class, res.Detail = classifyError(err, tr.connected(), tr.inTLS())
		return res
	}
	if !c.cfg.Expect.Match(res.Status) {
		res.Detail = fmt.Sprintf("HTTP %d", res.Status)
		if res.Status >= 500 {
			res.Class = HTTP5xx
		} else {
			res.Class = AssertionFail
		}
	}
	return res
}

// trackedConn counts the bytes handed to the kernel.
type trackedConn struct {
	net.Conn
	written atomic.Int64
}

func (c *trackedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.written.Add(int64(n))
	return n, err
}

// trace watches one request. Hooks can run on net/http's own goroutines.
type trace struct {
	mu       sync.Mutex
	attempts []attempt
	tls      bool
}

type attempt struct {
	conn  *trackedConn
	start int64 // conn.written when this attempt got the connection
	end   int64 // conn.written when the next attempt began
}

func (t *trace) hooks() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			conn := info.Conn
			if tc, ok := conn.(*tls.Conn); ok {
				conn = tc.NetConn()
			}
			tracked, _ := conn.(*trackedConn)
			t.mu.Lock()
			defer t.mu.Unlock()
			if n := len(t.attempts); n > 0 && t.attempts[n-1].conn != nil {
				t.attempts[n-1].end = t.attempts[n-1].conn.written.Load()
			}
			a := attempt{conn: tracked}
			if tracked != nil {
				a.start = tracked.written.Load()
			}
			t.attempts = append(t.attempts, a)
		},
		TLSHandshakeStart: func() { t.setTLS(true) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				t.setTLS(false)
			}
		},
	}
}

func (t *trace) setTLS(v bool) {
	t.mu.Lock()
	t.tls = v
	t.mu.Unlock()
}

func (t *trace) connected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.attempts) > 0
}

func (t *trace) inTLS() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tls
}

// minRequestBytes separates a sent request from a TLS close_notify alert, which
// is all that is written when a dead connection is discarded before use. Every
// request sent here is longer than this, and is flushed in one write.
const minRequestBytes = 64

// hiddenDisconnect reports whether an earlier attempt was sent on a connection
// that then broke. When a reused connection fails, net/http silently resends
// idempotent requests on another one, and the caller sees a success. Clients
// that do not retry, and every POST, would have failed. An attempt whose
// request never left this machine is safe to resend, so it does not count.
func (t *trace) hiddenDisconnect() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := 0; i < len(t.attempts)-1; i++ {
		if a := t.attempts[i]; a.conn == nil || a.end-a.start >= minRequestBytes {
			return true
		}
	}
	return false
}

// Result is the outcome of one scheduled request.
type Result struct {
	// Offset is when the request was due, counted from the start of the run.
	Offset time.Duration
	// Latency runs from when the request was due, not from when it was sent, so
	// a stall also shows up on the requests it delayed.
	Latency time.Duration
	Mode    Mode
	Status  int
	Class   Class
	Detail  string
	// Retried is set when net/http hid the failure behind a second attempt.
	Retried bool
}

// HasLatency reports whether Latency describes the service. A refused or reset
// connection fails fast, and counting it would make P99 look better.
func (r Result) HasLatency() bool {
	switch r.Class {
	case OK, Timeout, HTTP5xx, AssertionFail:
		return true
	}
	return false
}
