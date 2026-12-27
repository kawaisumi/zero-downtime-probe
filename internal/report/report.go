// Package report renders a run for terminals, pull requests and programs.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/gate"
	"github.com/kawaisumi/zero-downtime-probe/internal/metrics"
	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
	"github.com/kawaisumi/zero-downtime-probe/internal/runner"
)

// Verdict is the one-word result.
type Verdict string

const (
	Pass          Verdict = "pass"
	Fail          Verdict = "fail"
	CommandFailed Verdict = "command_failed"
	WarmupFailed  Verdict = "warmup_failed"
	Interrupted   Verdict = "interrupted"
)

// Data is everything a report shows.
type Data struct {
	Version  string
	Config   probe.Config
	Outcome  runner.Outcome
	Checks   []gate.Check
	Verdict  Verdict
	ExitCode int
	Limits   gate.Limits
	Warmup   time.Duration
	Cooldown time.Duration
	// Kubernetes is set when the command mentions a Kubernetes tool.
	Kubernetes bool
}

// target drops the parts of a URL that may hold secrets.
func target(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid URL)"
	}
	clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	return clean.String()
}

func (d Data) headline() string {
	s := d.Outcome.Summary
	switch d.Verdict {
	case Pass:
		if s.Errors == 0 {
			return fmt.Sprintf("PASS: no failed requests out of %d", s.Requests)
		}
		return fmt.Sprintf("PASS: %d of %d requests failed, within the limits", s.Errors, s.Requests)
	case WarmupFailed:
		if s.OnlyDropped() {
			return "DEPLOY NOT RUN: this machine could not check the service"
		}
		return "DEPLOY NOT RUN: the service was already failing before the deploy"
	case CommandFailed:
		if d.Outcome.Command.StartError != "" {
			return "COMMAND FAILED: it could not be started"
		}
		return fmt.Sprintf("COMMAND FAILED: %s exited with code %d", d.Outcome.Command.Name, d.Outcome.Command.ExitCode)
	case Interrupted:
		return fmt.Sprintf("INTERRUPTED: partial results, %d of %d requests failed", s.Errors, s.Requests)
	}
	if s.Errors == 0 {
		return "FAIL: a limit was exceeded"
	}
	return fmt.Sprintf("FAIL: %d of %d requests failed", s.Errors, s.Requests)
}

// quickCommand is less than a real deploy takes. Rolling three small pods on a
// fast machine took 1.8 seconds, so this cannot be much higher.
const quickCommand = time.Second

// gracePeriod is the default time that Kubernetes gives an old pod to exit.
const gracePeriod = 30 * time.Second

// lateDrop is how long after the command failures no longer belong to the switch
// itself, but to an old process that was slow to go away.
const lateDrop = 5 * time.Second

// fewOpen is how many requests should at least be open at any moment. A process
// that exits breaks only the requests that it is working on, so with fewer than
// this, it can go away without breaking any.
const fewOpen = 0.5

// Warning codes are a public interface: programs match on them.
const (
	warnNothingWatched = "nothing_watched"
	warnVeryShort      = "command_very_short"
	warnCooldown       = "cooldown_may_be_short"
	warnFewOpen        = "few_open_requests"
	warnLowRate        = "low_rate"
	warnSlow           = "slow_requests"
	warnBlindSpot      = "blind_spot"
	warnCloseRaces     = "close_races"
	warnLongAnswers    = "long_answers"
	warnDownAtEnd      = "down_at_end"
	warnFailingAtEnd   = "failing_at_end"
	warnUnknownAtEnd   = "unknown_at_end"
)

// WarningCodes lists every code that a report can have.
var WarningCodes = []string{warnNothingWatched, warnVeryShort, warnCooldown, warnFewOpen, warnLowRate, warnSlow, warnBlindSpot, warnCloseRaces, warnLongAnswers, warnDownAtEnd, warnFailingAtEnd, warnUnknownAtEnd}

// advice is one sentence or two for people. With a code, it is also a warning that
// programs can act on: the result may not mean what it seems to.
type advice struct{ code, text string }

func (d Data) hints() []string {
	var out []string
	for _, a := range d.advice() {
		out = append(out, a.text)
	}
	return out
}

// advice explains the failures, or warns about what a pass may have missed.
func (d Data) advice() []advice {
	s, cmd := d.Outcome.Summary, d.Outcome.Command
	var out []advice
	add := func(text string) { out = append(out, advice{text: text}) }
	warn := func(code, format string, args ...any) {
		out = append(out, advice{code, fmt.Sprintf(format, args...)})
	}
	state, last := ending(s.Seconds)
	succeeded := cmd != nil && cmd.Started && !cmd.Failed()

	// Without a deploy, or when nothing ever worked, a deploy is not the reason.
	neverWorked := s.Requests > 0 && s.Errors == s.Requests && !s.OnlyDropped()
	if neverWorked {
		// The end is as bad as the rest, and programs must hear about it.
		code := ""
		if state == endDown && d.Verdict != WarmupFailed && d.Verdict != Interrupted {
			code = warnDownAtEnd
		}
		out = append(out, advice{code, neverWorkedHint(s.Causes)})
	}
	if d.Verdict == WarmupFailed && !s.OnlyDropped() {
		if !neverWorked {
			add("The service was unstable before the deploy, so look for the reason there.")
		}
		add("The command was not run. To deploy anyway, for example to repair the service, add --warmup 0. Failures from before the repair then still count, so expect a FAIL.")
	}
	// A deploy that repairs the service did not cause the failures before it.
	repair := cmd != nil && d.Warmup == 0 && !neverWorked && len(s.Windows) > 0 && s.Windows[0].From == 0 && !s.OnlyDropped()
	if repair {
		add("Requests failed from the very start, so these failures may be older than the deploy.")
	}
	if !neverWorked && d.Verdict != WarmupFailed && !(repair && len(s.Windows) == 1) {
		late := succeeded && state != endDown && len(s.Windows) > 0 && time.Duration(s.Windows[0].From)*time.Second >= cmd.EndAt+lateDrop
		if text := likelyCause(s, late); text != "" {
			add(text)
		}
	}
	if slices.ContainsFunc(s.Causes, func(c metrics.Cause) bool { return c.Class == probe.Dropped }) {
		warn(warnBlindSpot, "DROPPED: this machine could not keep up, so the run has a blind spot. Lower --rps, raise its limits (ulimit -n), or use a larger runner.")
	}

	if d.Verdict != WarmupFailed && d.Verdict != Interrupted && !neverWorked {
		switch state {
		case endDown:
			text := "Every request in the last %ds failed, so the service may still be down."
			if succeeded {
				text += " The command succeeded, so the new version may be broken: check it, and consider rolling back."
			}
			warn(warnDownAtEnd, text, last)
		case endFailing:
			warn(warnFailingAtEnd, "Some requests still failed in the last %ds, so the problem may not be over. Check the service.", last)
		case endUnknown:
			warn(warnUnknownAtEnd, "When probing ended, this machine could not send requests, so nothing is known about the service at that time. Check it yourself.")
		}
	}

	switch {
	case d.Verdict == CommandFailed && cmd.StartError != "":
	case d.Verdict == CommandFailed && cmd.ExitCode == 1 && strings.TrimSuffix(cmd.Name, ".exe") == "zdprobe":
		add("The inner zdprobe found failures, but the command inside it succeeded, so the new version is probably live. Do not deploy again because of this result.")
	case d.Verdict == CommandFailed && s.Requests > 0 && s.Errors == 0:
		add("No request failed until probing ended, so the service was still answering. The deploy may be half done: check its state, and then repair it or roll back.")
	case d.Verdict == CommandFailed:
		add("The deploy may be half done: check its state, and then repair it or roll back.")
	case d.Verdict == Interrupted && cmd != nil && cmd.Started && cmd.Failed():
		add("The command was interrupted, so the deploy may be half done: check its state.")
	case d.Verdict == Fail && succeeded && !neverWorked && state != endDown:
		add("The command itself succeeded, so the new version is probably live. Do not deploy again because of this result: that repairs nothing, and can drop requests again.")
	}
	if succeeded && cmd.Watched == 0 {
		warn(warnNothingWatched, "No request was sent after the command started, so this run saw nothing of the deploy. Raise --rps or --cooldown.")
	}
	if d.Verdict != Pass {
		return out
	}

	// The rest is about what a pass may have missed. Several can apply: a quick
	// command, for example, does not make the old pods go away.
	if s.Latency.Max >= slowNote && d.stallUnseen() {
		warn(warnSlow, "The slowest request took %s, and no limit covers short stalls. Add --max-second-p99 to fail on them.", gate.Millis(s.Latency.Max))
	}
	if s.CloseRaces > 0 {
		warn(warnCloseRaces, "Close races: %d. A request met a reused connection that the server had already closed when it can have arrived, and worked on a second attempt, so it does not count as failed. Browsers retry too, but a POST request would have failed. To avoid it, answer with \"Connection: close\" for some seconds before a process exits.", s.CloseRaces)
	}
	if s.CutShort > 0 {
		warn(warnLongAnswers, "%d answers were longer than 1 MB. To spare the service, only the first part was read and the connection was closed, so this run cannot see answers that break off later, and reuses fewer connections. Probe a smaller page.", s.CutShort)
	}
	if d.Config.RPS > 0 && d.Config.RPS < 1 {
		warn(warnLowRate, "At %g requests/s, an interruption shorter than %.0fs can go unnoticed. Raise --rps.", d.Config.RPS, 1/d.Config.RPS)
	}
	if !succeeded {
		return out
	}
	took := cmd.EndAt - cmd.StartAt
	if took < quickCommand {
		warn(warnVeryShort, "The command took only %.1fs. Make sure that it really deployed something, and that it waits until the deploy is done, as kubectl rollout status does. Otherwise this pass proves nothing.", took.Seconds())
	}
	if d.Kubernetes && d.Cooldown <= gracePeriod {
		warn(warnCooldown, "Old pods may live for up to 30s after the command, and drop connections when they are killed. Use --cooldown 35s, or more if terminationGracePeriodSeconds is above 30.")
	}
	if open := d.Config.RPS * s.Latency.P50.Seconds(); s.Latency.Samples > 0 && open < fewOpen && took >= quickCommand {
		warn(warnFewOpen, "The URL answers so fast (P50 %s) that most of the time no request was open. A process that exits breaks only open requests, so users of slower pages may see failures that this run missed. Probe a URL that takes as long as real traffic, or raise --rps.", gate.Millis(s.Latency.P50))
	}
	return out
}

// likelyCause explains the most frequent failure and what to do about it. The
// others mostly have the same reason, and a list of advice does not get read.
func likelyCause(s metrics.Summary, late bool) string {
	for _, c := range merged(s.Causes) {
		dropped := c.class == probe.ConnReset || c.class == probe.TCPDialErr || c.class == probe.Timeout
		switch {
		case late && dropped:
			return fmt.Sprintf("%s: this began long after the command had finished. An old process may have ignored SIGTERM until it was killed. Make it finish its requests and exit on SIGTERM.", c.class)
		case c.class == probe.ConnReset && s.Errors <= 2 && c.modes == string(probe.Keepalive):
			return "CONN_RESET_OR_EOF: the server closed a reused connection just as a request was sent. That happens when a process exits without finishing its requests, but also when it closes idle connections in a clean shutdown. To tell clients in time, answer with \"Connection: close\" for some seconds before the process exits."
		case c.class == probe.ConnReset:
			return "CONN_RESET_OR_EOF: the server closed connections that still had requests on them, as a process does when it exits at once. Finish open requests on SIGTERM. On Kubernetes, also add a preStop sleep, so that traffic moves away first."
		case c.class == probe.TCPDialErr:
			return "TCP_DIAL_ERR: nothing was listening. Usually the old process stopped before the new one accepted connections. Start the new one first, and stop the old one once traffic has moved. On Kubernetes, check the readiness probe, and add a preStop sleep so that endpoints update before the process exits."
		case c.class == probe.Timeout && c.detail == "while connecting":
			return "TIMEOUT while connecting: traffic went to an address that no longer answers, such as a removed server or pod. Move traffic away before removing it. On Kubernetes, add a preStop sleep so that endpoints update before the pod goes away."
		case c.class == probe.Timeout:
			return "TIMEOUT: requests hung. The new version may get traffic before it can serve, or the old one may have gone without closing its connections."
		case c.detail == "HTTP 502" || c.detail == "HTTP 503" || c.detail == "HTTP 504":
			return strings.TrimPrefix(c.detail, "HTTP ") + ": a load balancer or ingress usually sends this when it has no healthy backend, or when a backend dropped its connection."
		}
	}
	return ""
}

// stallUnseen reports whether a short stall can pass the latency limits. A limit
// on the whole run's P99 does not see one, because it affects too few requests.
func (d Data) stallUnseen() bool {
	l := d.Limits
	if l.MaxSecondP99 != nil {
		return false
	}
	// Within the user's own limit it is not slow, and beyond it the run failed.
	return l.MaxP99 == nil || d.Outcome.Summary.Latency.Max > *l.MaxP99 && d.Outcome.Summary.Latency.P99 <= *l.MaxP99
}

type endState int

const (
	endHealthy endState = iota
	endFailing          // some of the last requests failed
	endDown             // all of them did
	endUnknown          // this machine could not send any
)

// endSample is how many requests it takes to call the service down. One lost
// request at a low rate must not lead to a rollback.
const endSample = 5

// ending looks at the last requests of the run, and says how many seconds they
// cover. Requests that never left this machine say nothing about the service.
func ending(seconds []metrics.Second) (state endState, last int) {
	sent, failed := 0, 0
	for _, sec := range slices.Backward(seconds) {
		if sent == 0 && sec.Dropped > 0 && sec.Dropped == sec.Requests {
			return endUnknown, 0
		}
		last++
		sent += sec.Requests - sec.Dropped
		failed += sec.Errors - sec.Dropped
		if sent >= endSample {
			break
		}
	}
	switch {
	case failed == 0:
		return endHealthy, last
	case failed == sent && sent >= endSample:
		return endDown, last
	}
	return endFailing, last
}

// neverWorkedHint is for a run without a single success. That is rarely downtime,
// and more often a wrong URL.
func neverWorkedHint(causes []metrics.Cause) string {
	first := causes[0]
	for _, c := range causes {
		if c.Class != first.Class || c.Detail != first.Detail || c.Class != probe.AssertionFail && c.Class != probe.HTTP5xx {
			return "No request ever succeeded. Check --url, and that the service is running and can be reached from this machine."
		}
	}
	code := strings.TrimPrefix(first.Detail, "HTTP ")
	if first.Class == probe.HTTP5xx {
		return fmt.Sprintf("Every request got HTTP %s. The address answers, but the service behind it fails: check its logs, and the path in --url.", code)
	}
	fix := "check the path in --url and --method"
	switch {
	case code == "401" || code == "403":
		fix = "add credentials with --header"
	case strings.HasPrefix(code, "3"):
		fix = "redirects are not followed, so give the final address to --url"
	}
	text := fmt.Sprintf("Every request got HTTP %s, which looks like a wrong setting and not like downtime: %s.", code, fix)
	if len(code) != 3 || code[0] == '0' || code > "599" {
		return text // --expect-status does not take it
	}
	return text + fmt.Sprintf(" If HTTP %s is the right answer, add --expect-status %s.", code, code)
}

// slowNote is a delay that users notice. A stall shorter than --timeout is not a
// failure, so without a latency limit it would pass in silence.
const slowNote = 500 * time.Millisecond

// hintTitle fits hints that explain failures, or those that only warn.
func (d Data) hintTitle() string {
	if d.Outcome.Summary.Errors > 0 {
		return "Likely causes and next steps"
	}
	return "Worth a look"
}

func retryNote(s metrics.Summary) string {
	if s.Hidden == 0 {
		return ""
	}
	which := "1 of these was"
	if s.Hidden > 1 {
		which = fmt.Sprintf("%d of these were", s.Hidden)
	}
	return which + " hidden: Go's HTTP client retried on another connection, and the retry worked. Clients that do not retry, and most POST requests, would have failed."
}

// span formats a window. Both ends are inclusive in, exclusive out: errors only
// in second 34 read as 34s–35s.
func (d Data) span(w metrics.Window) (offsets, clock string) {
	from := d.Outcome.Start.Add(time.Duration(w.From) * time.Second)
	// The last second may be cut short.
	end := time.Duration(w.To+1) * time.Second
	if e := d.Outcome.Elapsed.Truncate(100 * time.Millisecond); e > time.Duration(w.To)*time.Second {
		end = min(end, e)
	}
	to := d.Outcome.Start.Add(end)
	return fmt.Sprintf("%ds–%gs", w.From, end.Seconds()), from.Format("15:04:05") + "–" + to.Format("15:04:05 MST")
}

// mergedCause is one kind of failure on either kind of connection. For people, who
// need no second line for the same thing. JSON keeps them apart.
type mergedCause struct {
	class  probe.Class
	detail string
	modes  string
	count  int
}

func merged(causes []metrics.Cause) []mergedCause {
	var out []mergedCause
	for _, c := range causes {
		i := slices.IndexFunc(out, func(m mergedCause) bool { return m.class == c.Class && m.detail == c.Detail })
		if i < 0 {
			out = append(out, mergedCause{c.Class, c.Detail, string(c.Mode), c.Count})
			continue
		}
		out[i].modes += " and " + string(c.Mode)
		out[i].count += c.Count
	}
	slices.SortStableFunc(out, func(a, b mergedCause) int { return b.count - a.count })
	return out
}

// failingSeconds is how many seconds of the run had a failure.
func failingSeconds(s metrics.Summary) int {
	n := 0
	for _, sec := range s.Seconds {
		if sec.Errors > 0 {
			n++
		}
	}
	return n
}

func (d Data) downtimeNote() string {
	s := d.Outcome.Summary
	return fmt.Sprintf("%d of %d seconds had failed requests.", failingSeconds(s), len(s.Seconds))
}

func causeList(causes []metrics.Cause) string {
	var parts []string
	shown, more := capped(merged(causes), maxCauses)
	for _, c := range shown {
		parts = append(parts, fmt.Sprintf("%d × %s (%s, %s)", c.count, c.class, c.detail, c.modes))
	}
	if more > 0 {
		parts = append(parts, fmt.Sprintf("and %d other kinds", more))
	}
	return strings.Join(parts, "; ")
}

// Limits for the reports that people read. A long outage, or a server that keeps
// changing its errors, must not make them endless. JSON has everything.
const (
	maxWindows = 20
	maxCauses  = 5
)

func capped[T any](list []T, limit int) (shown []T, more int) {
	if len(list) <= limit {
		return list, 0
	}
	return list[:limit], len(list) - limit
}

func (d Data) phases() string {
	c := d.Outcome.Command
	if c == nil || !c.Started {
		return ""
	}
	s := fmt.Sprintf("%s ran from %.1fs to %.1fs", c.Name, c.StartAt.Seconds(), c.EndAt.Seconds())
	if !c.Failed() && d.Outcome.Interrupted == nil {
		s += fmt.Sprintf(", and probing went on for %gs", d.Cooldown.Seconds())
	}
	return s
}

// notSeen says where the promise of a pass ends. Whether the deploy leaves old
// processes behind is unknown, so this is always there, and it is not a warning.
func (d Data) notSeen() string {
	if c := d.Outcome.Command; d.Verdict != Pass || c == nil {
		return ""
	}
	return fmt.Sprintf("anything later than %gs after the command, such as an old process that is killed late", d.Cooldown.Seconds())
}

// Terminal writes the summary for people at a terminal or reading a CI log.
func Terminal(w io.Writer, d Data) error {
	s := d.Outcome.Summary
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n\n", d.headline())
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  Target\t%s %s\n", d.Config.Method, target(d.Config.URL))
	fmt.Fprintf(tw, "  Probed\t%.1fs at %g requests/s\n", d.Outcome.Elapsed.Seconds(), d.Config.RPS)
	if p := d.phases(); p != "" {
		fmt.Fprintf(tw, "  Command\t%s\n", p)
	}
	if n := d.notSeen(); n != "" {
		fmt.Fprintf(tw, "  Not seen\t%s\n", n)
	}
	if s.Latency.Samples > 0 {
		fmt.Fprintf(tw, "  Latency\tP50 %s, P95 %s, P99 %s, max %s\n", gate.Millis(s.Latency.P50), gate.Millis(s.Latency.P95), gate.Millis(s.Latency.P99), gate.Millis(s.Latency.Max))
	}
	for _, m := range s.Modes {
		fmt.Fprintf(tw, "  %s\t%d requests, %d failed\n", d.modeName(m), m.Requests, m.Errors)
	}
	tw.Flush()

	if len(d.Checks) > 0 {
		b.WriteString("\nLimits\n")
		tw = tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		for _, c := range d.Checks {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t(limit %s)\n", passWord(c.Pass), c.Name, c.Actual, c.Limit)
		}
		tw.Flush()
	}
	if len(s.Windows) > 0 {
		b.WriteString("\nWhen it failed\n")
		shown, more := capped(s.Windows, maxWindows)
		for _, win := range shown {
			offsets, clock := d.span(win)
			fmt.Fprintf(&b, "  %s (%s)  %s\n", offsets, clock, causeList(win.Causes))
		}
		if more > 0 {
			fmt.Fprintf(&b, "  and %d more periods, all listed in the JSON report\n", more)
		}
		fmt.Fprintf(&b, "  %s\n", d.downtimeNote())
		if n := retryNote(s); n != "" {
			fmt.Fprintf(&b, "  %s\n", n)
		}
	}
	if hs := d.hints(); len(hs) > 0 {
		fmt.Fprintf(&b, "\n%s\n", d.hintTitle())
		for _, h := range hs {
			fmt.Fprintf(&b, "  %s\n", h)
		}
	}
	b.WriteString("\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// Markdown writes a report to paste into a pull or merge request.
func Markdown(w io.Writer, d Data) error {
	s := d.Outcome.Summary
	var b strings.Builder
	fmt.Fprintf(&b, "### Zero-downtime check: %s\n\n", md(d.headline()))
	fmt.Fprintf(&b, "Target %s, probed for %.1fs at %g requests/s.", code(d.Config.Method+" "+target(d.Config.URL)), d.Outcome.Elapsed.Seconds(), d.Config.RPS)
	if p := d.phases(); p != "" {
		fmt.Fprintf(&b, " %s.", md(p))
	}
	if n := d.notSeen(); n != "" {
		fmt.Fprintf(&b, " Not seen: %s.", n)
	}
	b.WriteString("\n")

	if len(d.Checks) > 0 {
		b.WriteString("\n| Limit | Allowed | Measured | Result |\n|---|---|---|---|\n")
		for _, c := range d.Checks {
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", c.Name, c.Limit, md(c.Actual), passWord(c.Pass))
		}
	}
	if len(s.Modes) > 0 {
		b.WriteString("\n| Connections | Requests | Failed | P99 |\n|---|---|---|---|\n")
		for _, m := range s.Modes {
			fmt.Fprintf(&b, "| %s | %d | %d | %s |\n", d.modeName(m), m.Requests, m.Errors, gate.Millis(m.P99))
		}
	}
	if len(s.Windows) > 0 {
		b.WriteString("\n**When it failed**\n\n| Seconds | Clock | Failures |\n|---|---|---|\n")
		windows, moreWindows := capped(s.Windows, maxWindows)
		for _, win := range windows {
			offsets, clock := d.span(win)
			var parts []string
			causes, more := capped(merged(win.Causes), maxCauses)
			for _, c := range causes {
				parts = append(parts, fmt.Sprintf("%d × %s %s, %s", c.count, code(string(c.class)), md(c.detail), c.modes))
			}
			if more > 0 {
				parts = append(parts, fmt.Sprintf("and %d other kinds", more))
			}
			fmt.Fprintf(&b, "| %s | %s | %s |\n", offsets, clock, strings.Join(parts, "<br>"))
		}
		if moreWindows > 0 {
			fmt.Fprintf(&b, "\nAnd %d more periods, all listed in the JSON report.\n", moreWindows)
		}
		fmt.Fprintf(&b, "\n%s\n", d.downtimeNote())
		if n := retryNote(s); n != "" {
			fmt.Fprintf(&b, "\n%s\n", n)
		}
	}
	if hs := d.hints(); len(hs) > 0 {
		fmt.Fprintf(&b, "\n**%s**\n\n", d.hintTitle())
		for _, h := range hs {
			fmt.Fprintf(&b, "- %s\n", h)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func passWord(ok bool) string {
	if ok {
		return "pass"
	}
	return "FAIL"
}

// modeName does not claim that connections were reused when the server closed each
// one after its answer. The first request on each connection never reuses one.
func (d Data) modeName(m metrics.ModeStats) string {
	if m.Mode == probe.Fresh {
		return "New connection each time"
	}
	if d.Outcome.Summary.Reused == 0 && m.Requests > d.Config.Connections && m.Errors < m.Requests {
		return "Reused connections (the server allowed none)"
	}
	return "Reused connections"
}

var mdEscaper = strings.NewReplacer(
	"&", "&amp;", "\\", "\\\\", "|", "\\|", "<", "&lt;", ">", "&gt;", "`", "\\`", "*", "\\*",
	"_", "\\_", "[", "\\[", "]", "\\]", "@", "@\u200b", "#", "\\#", "\n", " ", "\r", " ")

// md escapes text that a server, a URL or a command name can influence.
func md(s string) string { return mdEscaper.Replace(s) }

func code(s string) string {
	return "`" + strings.NewReplacer("`", "'", "|", "\\|", "\n", " ", "\r", " ").Replace(s) + "`"
}

// The JSON types are a public interface. Add fields freely, but raise
// schema_version before renaming, removing or changing one.
type jsonReport struct {
	SchemaVersion int           `json:"schema_version"`
	Tool          string        `json:"tool"`
	Version       string        `json:"version"`
	Verdict       Verdict       `json:"verdict"`
	ExitCode      int           `json:"exit_code"`
	Summary       string        `json:"summary"`
	Target        jsonTarget    `json:"target"`
	StartedAt     time.Time     `json:"started_at"`
	DurationS     float64       `json:"duration_s"`
	Command       *jsonCommand  `json:"command"`
	Requests      int           `json:"requests"`
	Errors        int           `json:"errors"`
	ErrorRate     float64       `json:"error_rate"`
	HiddenRetries int           `json:"hidden_retries"`
	CloseRaces    int           `json:"close_races"`
	LatencyMS     *jsonLatency  `json:"latency_ms"`
	Limits        []jsonCheck   `json:"limits"`
	Causes        []jsonCause   `json:"causes"`
	Windows       []jsonWindow  `json:"error_windows"`
	Seconds       []jsonSecond  `json:"seconds"`
	FailingS      int           `json:"failing_seconds"`
	Warnings      []jsonWarning `json:"warnings"`
	Hints         []string      `json:"hints"`
}

type jsonWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type jsonTarget struct {
	Method      string     `json:"method"`
	URL         string     `json:"url"`
	RPS         float64    `json:"rps"`
	Mode        probe.Mode `json:"connection_mode"`
	Connections int        `json:"connections"`
	TimeoutMS   float64    `json:"timeout_ms"`
}

type jsonCommand struct {
	Name     string  `json:"name"`
	Started  bool    `json:"started"`
	StartS   float64 `json:"start_s"`
	EndS     float64 `json:"end_s"`
	ExitCode *int    `json:"exit_code"`
}

type jsonLatency struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

type jsonCheck struct {
	Name   string `json:"name"`
	Limit  string `json:"limit"`
	Actual string `json:"actual"`
	Pass   bool   `json:"pass"`
}

type jsonCause struct {
	Class  probe.Class `json:"class"`
	Detail string      `json:"detail"`
	Mode   probe.Mode  `json:"connection_mode"`
	Count  int         `json:"count"`
}

type jsonWindow struct {
	StartS int         `json:"start_s"`
	EndS   int         `json:"end_s"` // exclusive
	From   time.Time   `json:"from"`
	To     time.Time   `json:"to"`
	Errors int         `json:"errors"`
	Causes []jsonCause `json:"causes"`
}

type jsonSecond struct {
	S        int     `json:"s"`
	Requests int     `json:"requests"`
	Errors   int     `json:"errors"`
	P99MS    float64 `json:"p99_ms"`
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func jsonCauses(causes []metrics.Cause) []jsonCause {
	out := []jsonCause{}
	for _, c := range causes {
		out = append(out, jsonCause{c.Class, c.Detail, c.Mode, c.Count})
	}
	return out
}

// JSON writes the full result for programs.
func JSON(w io.Writer, d Data) error {
	s, o := d.Outcome.Summary, d.Outcome
	r := jsonReport{
		SchemaVersion: 1, Tool: "zdprobe", Version: d.Version,
		Verdict: d.Verdict, ExitCode: d.ExitCode, Summary: d.headline(),
		Target:    jsonTarget{d.Config.Method, target(d.Config.URL), d.Config.RPS, d.Config.Mode, d.Config.Connections, ms(d.Config.Timeout)},
		StartedAt: o.Start.UTC(), DurationS: o.Elapsed.Seconds(),
		Requests: s.Requests, Errors: s.Errors, ErrorRate: s.ErrorRate(), HiddenRetries: s.Hidden, CloseRaces: s.CloseRaces,
		Limits: []jsonCheck{}, Causes: jsonCauses(s.Causes), Windows: []jsonWindow{}, Seconds: []jsonSecond{}, Hints: append([]string{}, d.hints()...),
	}
	r.FailingS, r.Warnings = failingSeconds(s), []jsonWarning{}
	for _, a := range d.advice() {
		if a.code != "" {
			r.Warnings = append(r.Warnings, jsonWarning{a.code, a.text})
		}
	}
	if c := o.Command; c != nil {
		r.Command = &jsonCommand{Name: c.Name, Started: c.Started, StartS: c.StartAt.Seconds(), EndS: c.EndAt.Seconds()}
		if c.Started {
			r.Command.ExitCode = &c.ExitCode
		}
	}
	if s.Latency.Samples > 0 {
		r.LatencyMS = &jsonLatency{ms(s.Latency.P50), ms(s.Latency.P95), ms(s.Latency.P99), ms(s.Latency.Max)}
	}
	for _, c := range d.Checks {
		r.Limits = append(r.Limits, jsonCheck(c))
	}
	for _, win := range s.Windows {
		r.Windows = append(r.Windows, jsonWindow{
			win.From, win.To + 1,
			o.Start.Add(time.Duration(win.From) * time.Second).UTC(), o.Start.Add(time.Duration(win.To+1) * time.Second).UTC(),
			win.Errors, jsonCauses(win.Causes),
		})
	}
	for _, sec := range s.Seconds {
		r.Seconds = append(r.Seconds, jsonSecond{sec.Index, sec.Requests, sec.Errors, ms(sec.P99)})
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}
