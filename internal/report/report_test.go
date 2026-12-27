package report

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/gate"
	"github.com/kawaisumi/zero-downtime-probe/internal/metrics"
	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
	"github.com/kawaisumi/zero-downtime-probe/internal/runner"
)

// An hour of outages with ever-changing errors.
func TestReadableReportsStayShort(t *testing.T) {
	var rec metrics.Recorder
	for i := range 36_000 {
		sec := i / 10
		if sec%4 != 0 {
			continue
		}
		rec.Add(probe.Result{Offset: time.Duration(sec) * time.Second, Class: probe.HTTP5xx, Detail: fmt.Sprintf("HTTP %d", 500+i%100)})
	}
	d := Data{Outcome: runner.Outcome{Summary: rec.Summarize()}, Verdict: Fail}
	for name, render := range map[string]func(io.Writer, Data) error{"terminal": Terminal, "Markdown": Markdown} {
		var b strings.Builder
		if err := render(&b, d); err != nil {
			t.Fatal(err)
		}
		if b.Len() > 10_000 || !strings.Contains(b.String(), "880 more periods") {
			t.Errorf("the %s report has %d bytes, or does not say what it left out", name, b.Len())
		}
	}
}

func TestMarkdownIsEscaped(t *testing.T) {
	for in, want := range map[string]string{
		"&commat;name": "&amp;commat;name",
		"@name":        "@\u200bname",
		"a|b":          `a\|b`,
		"<img>":        "&lt;img&gt;",
		"[x](y)":       `\[x\](y)`,
	} {
		if got := md(in); got != want {
			t.Errorf("md(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRetryNoteGrammar(t *testing.T) {
	for n, want := range map[int]string{0: "", 1: "1 of these was hidden", 2: "2 of these were hidden"} {
		if got := retryNote(metrics.Summary{Hidden: n}); !strings.HasPrefix(got, want) || (n == 0) != (got == "") {
			t.Errorf("retryNote for %d: %q", n, got)
		}
	}
}

// A machine that cannot send is not a wrong URL.
func TestDroppedRequestsAreNotAWrongSetting(t *testing.T) {
	var rec metrics.Recorder
	rec.Add(probe.Result{Class: probe.Dropped, Detail: "this machine was paused or overloaded"})
	hints := Data{Outcome: runner.Outcome{Summary: rec.Summarize()}, Verdict: Fail}.hints()
	if !strings.HasPrefix(hints[0], "DROPPED") || strings.Contains(strings.Join(hints, " "), "--url") {
		t.Errorf("got %q", hints)
	}
}

// Programs and AI agents read the JSON, so the reference must explain all of it.
func TestReferenceCoversTheJSON(t *testing.T) {
	reference, err := os.ReadFile(filepath.Join("..", "..", "docs", "reference.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(reference), "\n## JSON report\n")
	if !found {
		t.Fatal("docs/reference.md has no section on the JSON report")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for _, v := range []Verdict{Pass, Fail, CommandFailed, WarmupFailed, Interrupted} {
		if !strings.Contains(section, "`"+string(v)+"`") {
			t.Errorf("the verdict %s is missing", v)
		}
	}
	for _, code := range WarningCodes {
		if !strings.Contains(section, "| `"+code+"` |") {
			t.Errorf("the warning %s is missing", code)
		}
	}
	var b strings.Builder
	if err := JSON(&b, Data{}); err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(b.String()), &fields); err != nil {
		t.Fatal(err)
	}
	// The sample must have exactly the real fields.
	_, sample, _ := strings.Cut(section, "```json\n")
	sample, _, _ = strings.Cut(sample, "```")
	var shown map[string]any
	if err := json.Unmarshal([]byte(sample), &shown); err != nil {
		t.Fatalf("the sample is not valid JSON: %v", err)
	}
	for name := range fields {
		if _, ok := shown[name]; !ok {
			t.Errorf("the sample lacks %s", name)
		}
	}
	for name := range shown {
		if _, ok := fields[name]; !ok {
			t.Errorf("the sample has %s, which does not exist", name)
		}
	}
}

func run(results ...probe.Result) metrics.Summary {
	var rec metrics.Recorder
	for _, r := range results {
		rec.Add(r)
	}
	return rec.Summarize()
}

// each makes n results in one second.
func each(second, n int, class probe.Class) []probe.Result {
	out := make([]probe.Result, n)
	for i := range out {
		out[i] = probe.Result{Offset: time.Duration(second) * time.Second, Class: class, Detail: "x"}
	}
	return out
}

// What a run says about its end can lead to a rollback, so it must be right.
func TestEnding(t *testing.T) {
	for name, c := range map[string]struct {
		results [][]probe.Result
		want    endState
	}{
		"healthy":                 {[][]probe.Result{each(0, 20, probe.HTTP5xx), each(1, 20, probe.OK)}, endHealthy},
		"down":                    {[][]probe.Result{each(0, 20, probe.OK), each(1, 20, probe.HTTP5xx)}, endDown},
		"some fail":               {[][]probe.Result{each(0, 20, probe.OK), each(1, 19, probe.OK), each(1, 1, probe.HTTP5xx)}, endFailing},
		"one lost at a low rate":  {[][]probe.Result{each(0, 1, probe.OK), each(1, 1, probe.OK), each(2, 1, probe.HTTP5xx)}, endFailing},
		"this machine is broken":  {[][]probe.Result{each(0, 20, probe.OK), each(1, 20, probe.Dropped)}, endUnknown},
		"partly sent and healthy": {[][]probe.Result{each(0, 20, probe.OK), each(1, 10, probe.Dropped), each(1, 10, probe.OK)}, endHealthy},
		"partly sent and down":    {[][]probe.Result{each(0, 20, probe.OK), each(1, 10, probe.Dropped), each(1, 10, probe.HTTP5xx)}, endDown},
	} {
		if got, _ := ending(run(slices.Concat(c.results...)...).Seconds); got != c.want {
			t.Errorf("%s: got %d, want %d", name, got, c.want)
		}
	}
}

func hintsFor(s metrics.Summary, d Data) string {
	d.Outcome.Summary = s
	return strings.Join(d.hints(), "\n")
}

func TestBrokenProberDoesNotBlameTheService(t *testing.T) {
	deployed := &runner.Command{Name: "sh", Started: true, EndAt: time.Minute, Watched: 9}
	d := Data{Verdict: Fail, Warmup: time.Second, Outcome: runner.Outcome{Command: deployed}}
	got := hintsFor(run(slices.Concat(each(0, 20, probe.OK), each(1, 20, probe.Dropped))...), d)
	if strings.Contains(got, "rolling back") || !strings.Contains(got, "nothing is known about the service") {
		t.Errorf("after a deploy: %s", got)
	}

	d = Data{Verdict: WarmupFailed, Outcome: runner.Outcome{Command: &runner.Command{Name: "sh"}}}
	d.Outcome.Summary = run(slices.Concat(each(0, 20, probe.OK), each(1, 20, probe.Dropped))...)
	got = d.headline() + "\n" + strings.Join(d.hints(), "\n")
	if strings.Contains(got, "--warmup 0") || strings.Contains(got, "service was") || !strings.Contains(got, "this machine could not") {
		t.Errorf("before a deploy: %s", got)
	}
}

func TestCooldownHintAtTheGracePeriod(t *testing.T) {
	for cooldown, want := range map[time.Duration]bool{30 * time.Second: true, 31 * time.Second: false} {
		d := Data{Verdict: Pass, Kubernetes: true, Cooldown: cooldown, Outcome: runner.Outcome{Command: &runner.Command{Name: "sh", Started: true, EndAt: time.Minute, Watched: 9}}}
		if got := hintsFor(run(each(0, 20, probe.OK)...), d); strings.Contains(got, "Use --cooldown 35s") != want {
			t.Errorf("cooldown %s: %q", cooldown, got)
		}
	}
}

func TestStallHintKnowsTheLimits(t *testing.T) {
	stall := run(append(each(0, 200, probe.OK), probe.Result{Latency: 900 * time.Millisecond})...)
	ms := func(n int) *time.Duration { d := time.Duration(n) * time.Millisecond; return &d }
	for _, c := range []struct {
		limits gate.Limits
		want   bool
	}{
		{gate.Limits{}, true},
		{gate.Limits{MaxP99: ms(300)}, true},
		{gate.Limits{MaxP99: ms(1000)}, false}, // the user calls this normal
		{gate.Limits{MaxSecondP99: ms(1000)}, false},
	} {
		if got := hintsFor(stall, Data{Verdict: Pass, Limits: c.limits}); strings.Contains(got, "short stalls") != c.want {
			t.Errorf("%+v: %q", c.limits, got)
		}
	}
}

func TestSingleResetMayBeAnIdleClose(t *testing.T) {
	for n, want := range map[int]bool{1: true, 20: false} {
		s := run(slices.Concat(each(0, 20, probe.OK), each(1, n, probe.ConnReset), each(2, 20, probe.OK))...)
		for i := range s.Causes {
			s.Causes[i].Mode = probe.Keepalive
		}
		if got := hintsFor(s, Data{Verdict: Fail}); strings.Contains(got, "idle connections") != want {
			t.Errorf("%d resets: %q", n, got)
		}
	}
}

func TestLikelyCauseIsOneAndFitsTheTime(t *testing.T) {
	cmd := &runner.Command{Name: "sh", Started: true, StartAt: 2 * time.Second, EndAt: 10 * time.Second, Watched: 9}
	d := Data{Verdict: Fail, Warmup: time.Second, Outcome: runner.Outcome{Command: cmd}}
	for _, c := range []struct {
		name  string
		at    int
		after probe.Class
		late  bool
	}{
		{"during the deploy", 5, probe.OK, false},
		{"just after it", 12, probe.OK, false},
		{"long after it", 25, probe.OK, true},
		{"long after it, and it stays down", 39, probe.ConnReset, false}, // the new version died
	} {
		var all []probe.Result
		for sec := range 40 {
			all = append(all, each(sec, 20, probe.OK)...)
		}
		all = append(all, each(c.at, 9, probe.ConnReset)...)
		all = append(all, each(c.at, 4, probe.TCPDialErr)...)
		all = append(all, each(40, 20, c.after)...)
		got := hintsFor(run(all...), d)
		if strings.Contains(got, "ignored SIGTERM") != c.late || strings.Contains(got, "exits at once") == c.late {
			t.Errorf("%s: %s", c.name, got)
		}
		if strings.Contains(got, "TCP_DIAL_ERR") {
			t.Errorf("%s: more than one cause: %s", c.name, got)
		}
	}
}

func TestOneLinePerKindOfFailure(t *testing.T) {
	var rec metrics.Recorder
	for i, n := range []int{3, 4, 5} {
		for range n {
			rec.Add(probe.Result{
				Class:  []probe.Class{probe.TCPDialErr, probe.TCPDialErr, probe.Timeout}[i],
				Mode:   []probe.Mode{probe.Fresh, probe.Keepalive, probe.Fresh}[i],
				Detail: []string{"refused", "refused", "slow"}[i],
			})
		}
	}
	want := "7 × TCP_DIAL_ERR (refused, keepalive and fresh); 5 × TIMEOUT (slow, fresh)"
	if got := causeList(rec.Summarize().Causes); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFailingSecondsAndTheCutLastOne(t *testing.T) {
	s := run(slices.Concat(each(0, 5, probe.HTTP5xx), each(1, 5, probe.OK), each(2, 1, probe.HTTP5xx), each(2, 4, probe.OK))...)
	d := Data{Verdict: Fail, Outcome: runner.Outcome{Summary: s, Elapsed: 2300 * time.Millisecond}}
	if got := d.downtimeNote(); got != "2 of 3 seconds had failed requests." {
		t.Error(got)
	}
	if got, _ := d.span(s.Windows[0]); got != "0s–2.3s" {
		t.Errorf("window: %s", got)
	}
	d.Outcome.Elapsed = 5 * time.Second
	if got, _ := d.span(s.Windows[0]); got != "0s–3s" {
		t.Errorf("window: %s", got)
	}
}

// Advice on what a pass may have missed only distracts from a result that is not one.
func TestPassReservationsStayOnPasses(t *testing.T) {
	r := each(0, 9, probe.OK)
	for i := range r {
		r[i].Latency = 2 * time.Second
	}
	s := run(r...)
	cmd := &runner.Command{Name: "sh", Started: true, EndAt: 2 * time.Second, Watched: 9}
	d := Data{Verdict: Pass, Warmup: time.Second, Outcome: runner.Outcome{Command: cmd}}
	d.Config.RPS = 0.5
	if got := hintsFor(s, d); !strings.Contains(got, "slowest request") || !strings.Contains(got, "can go unnoticed") {
		t.Errorf("pass: %s", got)
	}
	if d.notSeen() == "" {
		t.Error("a pass does not say what it has not seen")
	}
	d.Verdict = Fail
	if got := hintsFor(s, d); strings.Contains(got, "slowest request") || strings.Contains(got, "can go unnoticed") {
		t.Errorf("fail: %s", got)
	}
	if got := d.notSeen(); got != "" {
		t.Errorf("fail: not seen %s", got)
	}
}

func TestInterruptedDeployMayBeHalfDone(t *testing.T) {
	cmd := &runner.Command{Name: "sh", Started: true, ExitCode: 130, Watched: 9}
	d := Data{Verdict: Interrupted, Warmup: time.Second, Outcome: runner.Outcome{Command: cmd}}
	s := run(each(0, 9, probe.OK)...)
	if got := hintsFor(s, d); !strings.Contains(got, "may be half done") {
		t.Errorf("command cut off: %s", got)
	}
	cmd.ExitCode = 0
	if got := hintsFor(s, d); strings.Contains(got, "half done") {
		t.Errorf("command was finished: %s", got)
	}
}

func codesFor(s metrics.Summary, d Data) (codes []string) {
	d.Outcome.Summary = s
	for _, a := range d.advice() {
		if a.code != "" {
			codes = append(codes, a.code)
		}
	}
	return codes
}

func TestCloseRacesAreReported(t *testing.T) {
	r := each(0, 9, probe.OK)
	r[3].CloseRace, r[3].Reused = true, true
	s := run(r...)
	if s.Errors != 0 || s.CloseRaces != 1 || s.Reused != 1 {
		t.Errorf("errors %d, close races %d, reused %d", s.Errors, s.CloseRaces, s.Reused)
	}
	d := Data{Verdict: Pass}
	if got := codesFor(s, d); !slices.Equal(got, []string{warnCloseRaces}) {
		t.Errorf("codes: %q", got)
	}
	if got := codesFor(run(each(0, 9, probe.OK)...), d); len(got) != 0 {
		t.Errorf("without races: %q", got)
	}
}

func TestLongAnswersAreReported(t *testing.T) {
	r := each(0, 9, probe.OK)
	r[3].CutShort = true
	if got := codesFor(run(r...), Data{Verdict: Pass}); !slices.Equal(got, []string{warnLongAnswers}) {
		t.Errorf("codes: %q", got)
	}
}

func TestBlindSpotHasACode(t *testing.T) {
	d := Data{Verdict: Pass}
	s := run(slices.Concat(each(0, 9, probe.OK), each(1, 9, probe.Dropped), each(2, 9, probe.OK))...)
	if got := codesFor(s, d); !slices.Equal(got, []string{warnBlindSpot}) {
		t.Errorf("codes: %q", got)
	}
}

// The failures from before a repair have no cause to look for in the deploy.
func TestRepairIsNotAskedForACause(t *testing.T) {
	cmd := &runner.Command{Name: "sh", Started: true, StartAt: 0, EndAt: 2 * time.Second, Watched: 9}
	d := Data{Verdict: Fail, Outcome: runner.Outcome{Command: cmd}}
	before := each(0, 9, probe.TCPDialErr)
	good := slices.Concat(each(1, 9, probe.OK), each(2, 9, probe.OK), each(3, 9, probe.OK), each(4, 9, probe.OK))
	if got := hintsFor(run(slices.Concat(before, good)...), d); !strings.Contains(got, "older than the deploy") || strings.Contains(got, "TCP_DIAL_ERR") {
		t.Errorf("only before the repair: %s", got)
	}
	later := slices.Concat(before, good, each(5, 9, probe.TCPDialErr), each(6, 9, probe.OK))
	if got := hintsFor(run(later...), d); !strings.Contains(got, "TCP_DIAL_ERR") {
		t.Errorf("later too: %s", got)
	}
}

func TestReusedConnectionsAreNotClaimed(t *testing.T) {
	d := Data{Verdict: Pass}
	d.Config.Connections = 5
	r := each(0, 9, probe.OK)
	for i := range r {
		r[i].Mode = probe.Keepalive
	}
	name := func() string {
		d.Outcome.Summary = run(r...)
		return d.modeName(d.Outcome.Summary.Modes[0])
	}
	if got := name(); !strings.Contains(got, "allowed none") {
		t.Errorf("none reused: %s", got)
	}
	r[8].Reused = true
	if got := name(); got != "Reused connections" {
		t.Errorf("one reused: %s", got)
	}
	r = r[:5] // each connection is new once
	if got := name(); got != "Reused connections" {
		t.Errorf("too few to tell: %s", got)
	}
}

func TestOnlyUsableStatusCodesAreSuggested(t *testing.T) {
	for code, want := range map[string]bool{"404": true, "042": false, "42": false, "999": false} {
		got := neverWorkedHint([]metrics.Cause{{Class: probe.AssertionFail, Detail: "HTTP " + code}})
		if strings.Contains(got, "--expect-status") != want {
			t.Errorf("%s: %s", code, got)
		}
	}
}

func TestFailingAtTheEndHasACode(t *testing.T) {
	d := Data{Verdict: Fail}
	early := slices.Concat(each(0, 9, probe.OK), each(1, 4, probe.HTTP5xx), each(1, 9, probe.OK))
	if got := codesFor(run(slices.Concat(early, each(2, 9, probe.OK), each(3, 4, probe.HTTP5xx), each(3, 9, probe.OK))...), d); !slices.Equal(got, []string{warnFailingAtEnd}) {
		t.Errorf("failing at the end: %q", got)
	}
	if got := codesFor(run(slices.Concat(early, each(2, 20, probe.OK), each(3, 20, probe.OK))...), d); len(got) != 0 {
		t.Errorf("failing only before: %q", got)
	}
}
