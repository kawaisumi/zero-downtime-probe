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
	tlsConfig := &tls.Config{InsecureSkipVerify: cfg.Insecure} //nolint:gosec // opt-in flag
	// HTTP/1.1 only. HTTP/2 may lawfully replay requests after GOAWAY, which
	// would need different rules from the ones in trace.retriedAfterDisconnect.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Transport{
		// Proxy stays nil on purpose: a proxy would hide connection failures.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			ctx = dialContext(ctx)
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &trackedConn{Conn: conn}, nil
		},
		// TLS is set up here so that trackedConn sits on top of it. Below it, the
		// close_notify alert of a discarded connection would look like a request.
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			ctx = dialContext(ctx)
			raw, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			conf := tlsConfig.Clone()
			conf.ServerName, _, _ = net.SplitHostPort(addr)
			conn := tls.Client(raw, conf)
			hooks := httptrace.ContextClientTrace(ctx)
			if hooks != nil {
				hooks.TLSHandshakeStart()
			}
			err = conn.HandshakeContext(ctx)
			if hooks != nil {
				hooks.TLSHandshakeDone(conn.ConnectionState(), err)
			}
			if err != nil {
				raw.Close()
				return nil, &handshakeError{err}
			}
			return &trackedConn{Conn: conn}, nil
		},
		Protocols:           protocols,
		DisableKeepAlives:   fresh,
		DisableCompression:  true,
		MaxIdleConnsPerHost: 1,
		// The default of 10 MB per response is too much for a small CI runner.
		MaxResponseHeaderBytes: 256 << 10,
	}
}

type requestKey struct{}

// dialContext returns the context of the request that asked for a connection.
//
// net/http lets a dial go on after its request has ended, with no limit. When a
// service stops answering, those dials would pile up and bury it. With the
// context of the request, no dial outlives its request.
func dialContext(ctx context.Context) context.Context {
	if req, ok := ctx.Value(requestKey{}).(context.Context); ok {
		return req
	}
	return ctx
}

// handshakeError marks errors from the TLS handshake.
type handshakeError struct{ error }

func (e *handshakeError) Unwrap() error { return e.error }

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

	tr := &trace{cancel: cancel}
	ctx = httptrace.WithClientTrace(ctx, tr.hooks())
	ctx = context.WithValue(ctx, requestKey{}, ctx)
	req, err := http.NewRequestWithContext(ctx, c.cfg.Method, c.cfg.URL, nil)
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
		if resp.StatusCode != http.StatusSwitchingProtocols {
			// Read the whole body: a pod killed mid-response breaks here. After
			// a 101 there is no body, only a raw connection that never ends and
			// that ignores the context.
			_, err = io.Copy(io.Discard, resp.Body)
		}
		resp.Body.Close()
	}

	// This check comes first, because after a hidden retry err is usually nil.
	if tr.retriedAfterDisconnect() {
		res.Class, res.Detail = ConnReset, "reused connection dropped, then retried by net/http"
		res.Hidden = err == nil && c.cfg.Expect.Match(res.Status)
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

// trackedConn counts the bytes that net/http managed to send.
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
	cancel   context.CancelFunc // ends the request
}

type attempt struct {
	conn  *trackedConn
	start int64 // conn.written when this attempt got the connection
	end   int64 // conn.written when the next attempt began, or 0 for the last one
}

func (t *trace) hooks() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			conn := info.Conn.(*trackedConn) // both dial functions return this type
			t.mu.Lock()
			defer t.mu.Unlock()
			if n := len(t.attempts); n > 0 {
				t.attempts[n-1].end = t.attempts[n-1].conn.written.Load()
			}
			if t.sent() > maxSends-1 {
				// net/http resends as long as reused connections keep breaking.
				// Closing the connection makes sure that nothing more goes out.
				t.cancel()
				conn.Close()
			}
			t.attempts = append(t.attempts, attempt{conn: conn, start: conn.written.Load()})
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

// inTLS reports whether the request was still waiting for a handshake. A request
// that got a reused connection does not care about a handshake next to it.
func (t *trace) inTLS() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tls && len(t.attempts) == 0
}

// maxSends is how often one request may go out: once, and one retry.
const maxSends = 2

// sent counts the earlier attempts that reached the network. It needs t.mu.
func (t *trace) sent() int {
	n := 0
	for _, a := range t.attempts {
		if a.end > a.start {
			n++
		}
	}
	return n
}

// retriedAfterDisconnect reports whether an earlier attempt was sent on a connection
// that then broke. When a reused connection fails, net/http silently resends
// idempotent requests on another one, and the caller sees a success. Clients
// that do not retry, and every POST, would have failed. An attempt whose
// request never left this machine is safe to resend, so it does not count.
func (t *trace) retriedAfterDisconnect() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sent() > 0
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
	// Hidden is set when net/http covered up the failure with a second attempt
	// that succeeded.
	Hidden bool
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
