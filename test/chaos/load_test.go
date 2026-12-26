package chaos

import (
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// load counts what zdprobe does to a service.
type load struct {
	total, open, peak, conns atomic.Int64
}

func newLoad() *load { return &load{} }

// serve answers after delay, or never when delay is negative.
func (l *load) serve(t *testing.T, delay time.Duration) string {
	t.Helper()
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.total.Add(1)
		n := l.open.Add(1)
		defer l.open.Add(-1)
		for {
			peak := l.peak.Load()
			if n <= peak || l.peak.CompareAndSwap(peak, n) {
				break
			}
		}
		if delay < 0 {
			<-r.Context().Done()
			return
		}
		time.Sleep(delay)
		ok(w, r)
	}))
	s.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			l.conns.Add(1)
		case http.StateClosed, http.StateHijacked:
			l.conns.Add(-1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)
	return s.URL
}

func (l *load) requireAllClosed(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); l.conns.Load() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections are still open after the run", l.conns.Load())
		}
	}
}

// A service in trouble must not get more traffic because of zdprobe.
func TestStrugglingServiceIsNotOverloaded(t *testing.T) {
	t.Parallel()
	for name, delay := range map[string]time.Duration{"healthy": 0, "slow": 500 * time.Millisecond, "hanging": -1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLoad()
			url := l.serve(t, delay)
			zdprobe(t, "--url", url, "--rps", "100", "--duration", "3s", "--timeout", "1s")
			if n := l.total.Load(); n > 301 {
				t.Errorf("%d requests, want at most 301", n)
			}
			// 100 per second for up to 1 second, and the headroom.
			if n := l.peak.Load(); n > 160 {
				t.Errorf("%d requests at once, want at most 160", n)
			}
			l.requireAllClosed(t)
		})
	}
}

// Go resends requests when a reused connection breaks. That must stay at one
// retry each, or a crashing service would face a storm.
func TestRetriesAreBounded(t *testing.T) {
	t.Parallel()
	var arrived atomic.Int64
	seen := newSeen()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		arrived.Add(1)
		if seen(r.RemoteAddr) {
			hangUp(w, true)
			return
		}
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--rps", "100", "--duration", "2s", "--connection-mode", "keepalive")
	if n := arrived.Load(); n > int64(2*r.Requests) {
		t.Errorf("%d requests arrived for %d probes", n, r.Requests)
	}
	if n := arrived.Load(); n <= int64(r.Requests) {
		t.Errorf("%d requests arrived for %d probes, so nothing was retried and this proves nothing", n, r.Requests)
	}
}

// Drops and polite closes at random moments: every drop counts, nothing else.
func TestRandomClosesAreCountedExactly(t *testing.T) {
	t.Parallel()
	for name, dropRate := range map[string]float64{"polite only": 0, "with drops": 0.15} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var drops atomic.Int64
			seen := newSeen()
			url := serve(t, func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(time.Duration(rand.IntN(20)) * time.Millisecond)
				switch reused := seen(r.RemoteAddr); {
				case reused && rand.Float64() < dropRate:
					drops.Add(1)
					hangUp(w, false)
					return
				case rand.Float64() < 0.3:
					w.Header().Set("Connection", "close")
				}
				ok(w, r)
			})
			r := zdprobe(t, "--url", url, "--rps", "100", "--duration", "3s")
			r.requireDrops(t, int(drops.Load()))
		})
	}
}

// Many requests at once on one set of connections, so that retries often meet
// another connection that breaks too.
func TestDoubleDropsAreCountedExactly(t *testing.T) {
	t.Parallel()
	var drops atomic.Int64
	seen := newSeen()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if reused := seen(r.RemoteAddr); reused && rand.Float64() < 0.5 {
			drops.Add(1)
			hangUp(w, false)
			return
		}
		time.Sleep(50 * time.Millisecond)
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--rps", "100", "--connections", "1", "--connection-mode", "keepalive", "--duration", "3s")
	r.requireDrops(t, int(drops.Load()))
	if r.Errors == r.HiddenRetries {
		t.Error("no retry failed, so this proves nothing")
	}
}

// Following a redirect would send the user's headers to another server.
func TestRedirectsAreNotFollowed(t *testing.T) {
	t.Parallel()
	l := newLoad()
	other := l.serve(t, 0)
	url := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other, http.StatusFound) })
	r := zdprobe(t, "--url", url, "--header", "Authorization: Bearer x", "--rps", "20", "--duration", "500ms", "--expect-status", "3xx")
	r.requireExit(t, 0)
	if n := l.total.Load(); n != 0 {
		t.Errorf("%d requests reached the redirect target", n)
	}
}
