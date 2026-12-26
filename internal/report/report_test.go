package report

import (
	"fmt"
	"io"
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
