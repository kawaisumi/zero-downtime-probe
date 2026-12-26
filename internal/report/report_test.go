package report

import "testing"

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
