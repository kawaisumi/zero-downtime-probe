package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBadUsageExitsWith2(t *testing.T) {
	u := "http://127.0.0.1:1"
	cases := map[string][]string{
		"no arguments":          {},
		"unknown command":       {"probe"},
		"no url":                {"run"},
		"relative url":          {"run", "--url", "example.com"},
		"other scheme":          {"run", "--url", "ftp://example.com"},
		"unknown flag":          {"run", "--url", u, "--nope"},
		"zero rps":              {"run", "--url", u, "--rps", "0"},
		"tiny rps":              {"run", "--url", u, "--rps", "1e-10"},
		"NaN rps":               {"run", "--url", u, "--rps", "NaN"},
		"too many rps":          {"run", "--url", u, "--rps", "5000"},
		"too many open":         {"run", "--url", u, "--rps", "1000", "--timeout", "3s"},
		"bad mode":              {"run", "--url", u, "--connection-mode", "warm"},
		"bad status":            {"run", "--url", u, "--expect-status", "6xx"},
		"ambiguous error rate":  {"run", "--url", u, "--max-error-rate", "1"},
		"NaN error rate":        {"run", "--url", u, "--max-error-rate", "NaN%"},
		"zero p99":              {"run", "--url", u, "--max-p99", "0"},
		"bad header":            {"run", "--url", u, "--header", "novalue"},
		"header injection":      {"run", "--url", u, "--header", "A: b\r\nC: d"},
		"bad method":            {"run", "--url", u, "--method", "GET /"},
		"command without --":    {"run", "--url", u, "kubectl"},
		"empty command":         {"run", "--url", u, "--"},
		"missing program":       {"run", "--url", u, "--", "no-such-program-zz"},
		"duration with command": {"run", "--url", u, "--duration", "5s", "--", "go"},
		"warmup alone":          {"run", "--url", u, "--warmup", "5s"},
		"unwritable report":     {"run", "--url", u, "--report-md", "/no/such/dir/r.md"},
		"two reports to stdout": {"run", "--url", u, "--report-md", "-", "--report-json", "-"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := Main(args, &stdout, &stderr); code != ExitUsage {
				t.Errorf("exit code = %d, want %d", code, ExitUsage)
			}
			if stderr.Len() == 0 || stdout.Len() != 0 {
				t.Errorf("want a message on stderr only, got stdout %q", stdout.String())
			}
		})
	}
}

func TestParsePercent(t *testing.T) {
	for in, want := range map[string]float64{"0": 0, "0%": 0, "0.5%": 0.005, "100%": 1} {
		if got, err := parsePercent(in); err != nil || got != want {
			t.Errorf("parsePercent(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
}

// The README lists every flag, so a new flag cannot go undocumented.
func TestReadmeCoversEveryFlag(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	var help bytes.Buffer
	Main([]string{"help"}, &help, &help)
	for _, line := range strings.Split(help.String(), "\n") {
		if name, ok := strings.CutPrefix(line, "  --"); ok {
			name, _, _ = strings.Cut(name, " ")
			if !strings.Contains(string(readme), "`--"+name+"`") {
				t.Errorf("README.md does not mention --%s", name)
			}
		}
	}
}

func TestUsageErrorsSayWhatToWrite(t *testing.T) {
	u := "http://127.0.0.1:1"
	for _, c := range []struct {
		want string
		args []string
	}{
		{"such as 5s, 300ms or 2m", []string{"run", "--url", u, "--duration", "5"}},
		{"such as 5s, 300ms or 2m", []string{"run", "--url", u, "--max-p99", "300"}},
		{"want a whole number", []string{"run", "--url", u, "--connections", "2.5"}},
		{"want a number", []string{"run", "--url", u, "--rps", "fast"}},
		{"write --url URL", []string{"run", u}},
		{"write --url URL", []string{"run", "HTTPS://example.com"}},
		{"set both", []string{"run", "--url", u, "--max-second-errors", "25"}},
		{"the word run is missing", []string{"--url", u}},
	} {
		var stdout, stderr bytes.Buffer
		if code := Main(c.args, &stdout, &stderr); code != ExitUsage || !strings.Contains(stderr.String(), c.want) {
			t.Errorf("%q: exit code %d and %q, want %q", c.args, code, stderr.String(), c.want)
		}
	}
}

func TestMentionsKubernetes(t *testing.T) {
	for _, c := range []struct {
		command []string
		want    bool
	}{
		{[]string{"sh", "-c", "kubectl apply -f k8s/"}, true},
		{[]string{"/usr/bin/helm", "upgrade", "web"}, true},
		{[]string{"sh", "-c", "cd k8s;helm upgrade web ."}, true},
		{[]string{"sh", "-c", "my_helm_deploy"}, true},
		{[]string{"C:\\bin\\kubectl.exe", "apply"}, true},
		{[]string{"helmfile", "apply"}, true},
		{[]string{"sh", "-c", ": overwhelm"}, false},
		{[]string{"./helmet.sh"}, false},
		{[]string{"./deploy.sh"}, false},
		{nil, false},
	} {
		if got := mentionsKubernetes(c.command); got != c.want {
			t.Errorf("mentionsKubernetes(%q) = %v", c.command, got)
		}
	}
}
