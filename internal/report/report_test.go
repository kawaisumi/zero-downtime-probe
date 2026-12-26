package report

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	if len(hints) != 1 || !strings.HasPrefix(hints[0], "DROPPED") {
		t.Errorf("got %q", hints)
	}
}

// Programs and AI agents read the JSON, so the README must explain all of it.
func TestReadmeCoversTheJSON(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(readme), "\n## JSON report\n")
	if !found {
		t.Fatal("README.md has no section on the JSON report")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for _, v := range []Verdict{Pass, Fail, CommandFailed, WarmupFailed, Interrupted} {
		if !strings.Contains(section, "`"+string(v)+"`") {
			t.Errorf("the verdict %s is missing", v)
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
