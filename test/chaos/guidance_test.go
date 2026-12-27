package chaos

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/cli"
)

// These tests check that a result does not mislead: a pass says what it may have
// missed, and a failure says what to do next.

// requireHint checks all three reports, or that none of them has the text.
func (r result) requireHint(t *testing.T, text string, want bool) {
	t.Helper()
	for name, report := range map[string]string{"terminal": r.terminal, "Markdown": r.markdown, "JSON": strings.Join(r.Hints, "\n")} {
		if strings.Contains(report, text) != want {
			t.Errorf("%q in the %s report: %v, want %v\n%s", text, name, !want, want, report)
		}
	}
}

// dropsAfter answers normally, and drops every request once d has passed since
// the first one after deploy was set.
func dropsAfter(d time.Duration, deployed *atomic.Int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if at := deployed.Load(); at != 0 && time.Since(time.Unix(0, at)) > d {
			hangUp(w, true)
			return
		}
		ok(w, r)
	}
}

// Old pods can outlive the deploy command, and drop their connections only when
// they are killed.
func TestDropsAfterTheCommand(t *testing.T) {
	t.Parallel()
	needShell(t)
	run := func(cooldown string) result {
		var deployed atomic.Int64
		app := serve(t, dropsAfter(1500*time.Millisecond, &deployed))
		done := serve(t, func(http.ResponseWriter, *http.Request) { deployed.Store(time.Now().UnixNano()) })
		return zdprobe(t, "--url", app, "--rps", "50", "--warmup", "300ms", "--cooldown", cooldown, "--",
			"sh", "-c", "sleep 1.1; curl -s "+done+" # kubectl")
	}
	r := run("3s")
	r.requireExit(t, 1)
	r.requireOnly(t, "CONN_RESET_OR_EOF")

	// Too short a cooldown cannot see it, but must not keep quiet about that.
	r = run("200ms")
	r.requireExit(t, 0)
	r.requireHint(t, "Use --cooldown 35s", true)
	r.requireHint(t, "The command took only", false)
}

func TestCooldownHintOnlyWhereItHelps(t *testing.T) {
	t.Parallel()
	needShell(t)
	delay := 80 * time.Millisecond // like a normal page
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--warmup", "300ms", "--cooldown", "200ms", "--", "sh", "-c", "sleep 1.1")
	r.requireExit(t, 0)
	if r.codes() != "" || len(r.Hints) != len(r.Warnings) {
		t.Errorf("a clean run without Kubernetes got hints: %q", r.Hints)
	}
	for _, report := range []string{r.terminal, r.markdown} {
		if !strings.Contains(report, "anything later than 0.2s after the command") {
			t.Errorf("the report does not say where the pass ends:\n%s", report)
		}
	}
	if !strings.Contains(r.terminal, "probing went on for 0.2s") {
		t.Errorf("the report does not say how long it watched:\n%s", r.terminal)
	}
}

// "kubectl apply" without "rollout status" returns before anything happened.
func TestCommandThatReturnsAtOnceIsPointedOut(t *testing.T) {
	t.Parallel()
	needShell(t)
	for script, want := range map[string]int{"true": 1, "true # kubectl": 2} {
		r := zdprobe(t, "--url", serve(t, ok), "--warmup", "300ms", "--cooldown", "300ms", "--", "sh", "-c", script)
		r.requireExit(t, 0)
		r.requireHint(t, "Make sure that it really deployed something", true)
		if codes := map[int]string{1: "command_very_short", 2: "command_very_short cooldown_may_be_short"}[want]; r.codes() != codes {
			t.Errorf("%s: warnings %q, want %q", script, r.codes(), codes)
		}
		// One hint must not hide the other: a small rollout can be this quick.
		r.requireHint(t, "Use --cooldown 35s", want == 2)
		if len(r.Hints) != len(r.Warnings) {
			t.Errorf("%s: want %d hints, got %q", script, len(r.Warnings), r.Hints)
		}
	}
}

func TestBlockedDeploySaysHowToGoOn(t *testing.T) {
	t.Parallel()
	needShell(t)
	r := zdprobe(t, "--url", serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }), "--warmup", "300ms", "--", "true")
	r.requireExit(t, 4)
	r.requireHint(t, "add --warmup 0", true)
	r.requireHint(t, "preStop", false) // no deploy ran
	if n := strings.Count(r.terminal+r.stderr, "add --warmup 0"); n != 1 {
		t.Errorf("the way out is there %d times, want once:\n%s\n%s", n, r.stderr, r.terminal)
	}
}

// The advice above must work: the repair runs, and its result is honest.
func TestRepairDeploy(t *testing.T) {
	t.Parallel()
	needShell(t)
	var healthy atomic.Bool
	app := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(503)
			return
		}
		ok(w, r)
	})
	repair := serve(t, func(http.ResponseWriter, *http.Request) { healthy.Store(true) })
	r := zdprobe(t, "--url", app, "--warmup", "0", "--cooldown", "1500ms", "--", "sh", "-c", "sleep 0.3; curl -s "+repair)
	r.requireExit(t, 1)
	r.requireHint(t, "Do not deploy again", true)
	r.requireHint(t, "may be older than the deploy", true)
	r.requireHint(t, "a load balancer or ingress usually sends this", false)
}

func TestFailureSaysWhatToDoNext(t *testing.T) {
	t.Parallel()
	needShell(t)
	run := func(outage time.Duration) result {
		var deployed atomic.Int64
		app := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if at := deployed.Load(); at != 0 && time.Since(time.Unix(0, at)) < outage {
				hangUp(w, true)
				return
			}
			ok(w, r)
		})
		deploy := serve(t, func(http.ResponseWriter, *http.Request) { deployed.Store(time.Now().UnixNano()) })
		return zdprobe(t, "--url", app, "--warmup", "300ms", "--cooldown", "2500ms", "--", "curl", "-s", deploy)
	}
	r := run(500 * time.Millisecond)
	r.requireExit(t, 1)
	r.requireHint(t, "Do not deploy again", true)
	r.requireHint(t, "consider rolling back", false)

	r = run(time.Hour)
	r.requireExit(t, 1)
	r.requireHint(t, "consider rolling back", true)
	r.requireHint(t, "Do not deploy again", false)
}

// A wrong setting must not read like downtime.
func TestWrongSettingsAreRecognised(t *testing.T) {
	t.Parallel()
	status := func(code int) string {
		return serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/login?HUNTER2")
			w.WriteHeader(code)
		})
	}
	dead := httptest.NewServer(http.HandlerFunc(ok))
	dead.Close()
	for _, c := range []struct{ url, hint string }{
		{status(302), "redirects are not followed, so give the final address to --url"},
		{status(401), "add credentials with --header"},
		{status(403), "add --expect-status 403"},
		{status(404), "check the path in --url"},
		{status(500), "the service behind it fails"},
		{dead.URL, "No request ever succeeded"},
	} {
		r := zdprobe(t, "--url", c.url, "--duration", "300ms")
		r.requireExit(t, 1)
		r.requireHint(t, c.hint, true)
		if len(r.Hints) != 1 || r.codes() != "down_at_end" {
			t.Errorf("want one hint, got %q with codes %q", r.Hints, r.codes())
		}
	}
	// One success is enough to show that the settings are right.
	var n atomic.Int64
	r := zdprobe(t, "--duration", "1s", "--url", serve(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) > 1 {
			w.WriteHeader(403)
		}
	}))
	r.requireHint(t, "wrong setting", false)
}

func TestTimeoutsAreNotAlsoCalledSlow(t *testing.T) {
	t.Parallel()
	url := serve(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	r := zdprobe(t, "--url", url, "--timeout", "600ms", "--duration", "200ms")
	r.requireExit(t, 1)
	r.requireHint(t, "no limit covers short stalls", false)
}

// During the run, stderr says that it started and that something broke, once.
func TestLiveOutput(t *testing.T) {
	t.Parallel()
	target := strings.Replace(serve(t, http.NotFound), "http://", "http://u:HUNTER2@", 1) + "/?t=HUNTER2"
	var stdout, stderr syncBuffer
	start := time.Now()
	var seen time.Duration
	done := make(chan int, 1)
	go func() {
		done <- cli.Main([]string{"run", "--url", target, "--header", "X-Key: HUNTER2", "--duration", "2s", "--report-json", "-"}, &stdout, &stderr)
	}()
	for seen == 0 && time.Since(start) < 5*time.Second {
		if strings.Contains(stderr.String(), "first failure, in second 0: ASSERTION_FAIL (HTTP 404)") {
			seen = time.Since(start)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code := <-done; code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if seen == 0 || seen > time.Second {
		t.Errorf("the first failure was announced after %s, want at once", seen)
	}
	log := stderr.String()
	if !strings.Contains(log, "probing for 2s at 20 requests/s") || strings.Count(log, "first failure") != 1 {
		t.Errorf("want one line at the start and one at the first failure:\n%s", log)
	}
	if strings.Contains(log+stdout.String(), "HUNTER2") {
		t.Errorf("a secret leaked:\n%s", log)
	}
	if !json.Valid([]byte(stdout.String())) {
		t.Errorf("stdout is not clean JSON:\n%s", stdout.String())
	}
}

// 30 seconds of probing must not be reported as 31.
func TestFixedDurationIsExact(t *testing.T) {
	t.Parallel()
	r := zdprobe(t, "--url", serve(t, http.NotFound), "--rps", "20", "--duration", "2s")
	if r.Requests != 40 || len(r.Windows) != 1 || r.Windows[0].EndS != 2 {
		t.Errorf("%d requests, failures in %+v; want 40 requests in 0s to 2s", r.Requests, r.Windows)
	}
}

func TestLowercaseMethod(t *testing.T) {
	t.Parallel()
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(400)
		}
	})
	zdprobe(t, "--url", url, "--method", "post", "--duration", "300ms").requireExit(t, 0)
}

// Watching two URLs means putting one zdprobe inside the other, see README.md.
func TestNestedRuns(t *testing.T) {
	t.Parallel()
	needShell(t)
	bin := buildBinary(t)
	good, bad := serve(t, ok), serve(t, http.NotFound)
	for _, c := range []struct {
		outer, inner string
		want         int
	}{{good, good, 0}, {good, bad, 3}, {bad, good, 4}} {
		r := zdprobe(t, "--url", c.outer, "--warmup", "300ms", "--cooldown", "300ms", "--",
			bin, "run", "--url", c.inner, "--warmup", "0", "--cooldown", "300ms", "--", "true")
		r.requireExit(t, c.want)
		r.requireHint(t, "Do not deploy again", c.want == 3)
	}
}

// A limit on the whole run's P99 does not see a stall that hits few requests.
func TestStallBelowTheRunP99IsPointedOut(t *testing.T) {
	t.Parallel()
	var n atomic.Int64
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 50 {
			time.Sleep(700 * time.Millisecond)
		}
		ok(w, r)
	})
	r := zdprobe(t, "--url", url, "--rps", "200", "--duration", "2s", "--max-p99", "300ms")
	r.requireExit(t, 0)
	r.requireHint(t, "no limit covers short stalls", true)
}

// At a very low rate, no request may fall into the whole deploy.
func TestDeployThatNobodyWatchedDoesNotPass(t *testing.T) {
	t.Parallel()
	needShell(t)
	url := serve(t, ok)
	r := zdprobe(t, "--url", url, "--rps", "0.05", "--warmup", "200ms", "--cooldown", "200ms", "--", "sh", "-c", "sleep 1")
	r.requireExit(t, 1)
	r.requireHint(t, "saw nothing of the deploy", true)

	r = zdprobe(t, "--url", url, "--rps", "0.5", "--warmup", "200ms", "--cooldown", "200ms", "--", "sh", "-c", "sleep 2.2")
	r.requireExit(t, 0)
	r.requireHint(t, "an interruption shorter than 2s can go unnoticed", true)
	r.requireHint(t, "saw nothing of the deploy", false)
}

// An error budget must not hide a service that went down and stayed down.
func TestPassWithAServiceThatIsDownSaysSo(t *testing.T) {
	t.Parallel()
	start := time.Now()
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		if time.Since(start) > 1500*time.Millisecond {
			w.WriteHeader(503)
		}
	})
	r := zdprobe(t, "--url", url, "--rps", "50", "--duration", "3s", "--max-error-rate", "90%")
	r.requireExit(t, 0)
	r.requireHint(t, "the service may still be down", true)
	r.requireHint(t, "rolling back", false) // there was no deploy
}

// The service was fine for some of the warmup, so this is not a wrong setting,
// and no deploy is to blame.
func TestUnstableServiceBeforeTheDeploy(t *testing.T) {
	t.Parallel()
	needShell(t)
	var n atomic.Int64
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1)%2 == 0 {
			hangUp(w, true)
		}
	})
	r := zdprobe(t, "--url", url, "--warmup", "500ms", "--", "true")
	r.requireExit(t, 4)
	r.requireHint(t, "unstable before the deploy", true)
	r.requireHint(t, "CONN_RESET_OR_EOF: ", false)
}

// A process that exits breaks only open requests, and a fast URL has hardly any.
func TestFastURLIsPointedOut(t *testing.T) {
	t.Parallel()
	needShell(t)
	r := zdprobe(t, "--url", serve(t, ok), "--warmup", "300ms", "--cooldown", "200ms", "--", "sh", "-c", "sleep 1.1")
	r.requireExit(t, 0)
	if r.codes() != "few_open_requests" {
		t.Errorf("warnings: %q", r.codes())
	}
	r.requireHint(t, "Probe a URL that takes as long as real traffic", true)
}

// A deploy that failed or was stopped halfway needs a next step too.
func TestFailedCommandSaysWhatToDoNext(t *testing.T) {
	t.Parallel()
	needShell(t)
	r := zdprobe(t, "--url", serve(t, ok), "--warmup", "300ms", "--", "sh", "-c", "exit 7")
	r.requireExit(t, 3)
	r.requireHint(t, "the service was still answering", true)
	r.requireHint(t, "may be half done", true)

	var n atomic.Int64
	r = zdprobe(t, "--url", serve(t, func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) > 8 {
			w.WriteHeader(503)
		}
	}), "--warmup", "300ms", "--", "sh", "-c", "sleep 1; exit 7")
	r.requireExit(t, 3)
	r.requireHint(t, "the service was still answering", false)
	r.requireHint(t, "may be half done", true)
	r.requireHint(t, "rolling back", false) // nothing says that a new version is live
	if r.codes() != "down_at_end" {
		t.Errorf("warnings: %q", r.codes())
	}
}
