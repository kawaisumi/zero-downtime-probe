// Package cli reads flags, runs the probe and picks the exit code.
package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/gate"
	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
	"github.com/kawaisumi/zero-downtime-probe/internal/report"
	"github.com/kawaisumi/zero-downtime-probe/internal/runner"
)

// Exit codes are a public interface.
const (
	ExitPass          = 0
	ExitLimitExceeded = 1
	ExitUsage         = 2
	ExitCommandFailed = 3
	ExitWarmupFailed  = 4
)

// version is set at release time.
var version = ""

const usage = `zdprobe checks that a deployment causes no downtime. It sends light HTTP
traffic while you deploy, and fails if any request is dropped, refused, slow or
answered with an error.

Usage:
  zdprobe run --url URL [flags] -- COMMAND [ARGS...]   probe while COMMAND deploys
  zdprobe run --url URL [flags]                        probe for --duration
  zdprobe version

Examples:
  zdprobe run --url https://api.example.com/products -- ./deploy.sh
  zdprobe run --url https://api.example.com/products --cooldown 35s -- \
    sh -c 'kubectl apply -f k8s/ && kubectl rollout status deploy/web --timeout=5m'
  zdprobe run --url https://api.example.com/products --duration 90s --max-second-p99 1s

Probe a normal page. One that answers at once, such as /health, hides failures.

Exit codes:
  0  every limit was met
  1  a limit was exceeded; COMMAND succeeded, so do not deploy again
  2  wrong flags, or a report could not be written
  3  COMMAND failed, whether or not requests failed too
  4  the service was failing before COMMAND, which was therefore not run;
     add --warmup 0 to deploy anyway
  129, 130 or 143  interrupted (SIGHUP, Ctrl-C or SIGTERM); reports hold partial results

Flags:
`

type config struct {
	opts     runner.Options
	limits   gate.Limits
	reportMD string
	reportJS string
}

// Main runs the program and returns its exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return ExitUsage
	}
	switch args[0] {
	case "run":
	case "version", "--version", "-version":
		fmt.Fprintln(stdout, "zdprobe", Version())
		return ExitPass
	case "help", "--help", "-help", "-h":
		printUsage(stdout)
		return ExitPass
	default:
		if strings.HasPrefix(args[0], "-") {
			fmt.Fprint(stderr, "zdprobe: the word run is missing; write: zdprobe run --url URL. Run \"zdprobe help\" for usage.\n")
			return ExitUsage
		}
		// Not echoed: it may be a URL with a password in it.
		fmt.Fprint(stderr, "zdprobe: the first argument must be run, version or help. Run \"zdprobe help\" for usage.\n")
		return ExitUsage
	}

	cfg, err := parse(args[1:])
	if errors.Is(err, flag.ErrHelp) {
		printUsage(stdout)
		return ExitPass
	}
	if err != nil {
		fmt.Fprintf(stderr, "zdprobe: %v\nRun \"zdprobe help\" for usage.\n", err)
		return ExitUsage
	}
	return run(cfg, stdout, stderr)
}

func run(cfg config, stdout, stderr io.Writer) int {
	// Open the report files first: a bad path must not surface after a deploy.
	md, err := openReport(cfg.reportMD, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "zdprobe: --report-md: %v\n", err)
		return ExitUsage
	}
	defer md.Close()
	js, err := openReport(cfg.reportJS, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "zdprobe: --report-json: %v\n", err)
		return ExitUsage
	}
	defer js.Close()
	if sameFile(md, js) {
		fmt.Fprintln(stderr, "zdprobe: --report-md and --report-json must be different files")
		return ExitUsage
	}

	// When a report goes to stdout, nothing else may.
	human := stdout
	if cfg.reportMD == "-" || cfg.reportJS == "-" {
		human = stderr
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	if !signal.Ignored(syscall.SIGHUP) { // ignored under nohup, which must keep working
		signal.Notify(signals, syscall.SIGHUP)
	}
	defer signal.Stop(signals)
	// When the reader of our output goes away, Go would end this process, and the
	// deploy would go on without it. Catching the signal turns that into a write
	// error. Ignoring it instead would also change it for the command.
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)

	cfg.opts.Stdin, cfg.opts.Stdout, cfg.opts.Stderr = os.Stdin, human, stderr
	cfg.opts.Signals = signals
	cfg.opts.Logf = func(format string, a ...any) { fmt.Fprintf(stderr, "zdprobe: "+format+"\n", a...) }
	outcome := runner.Run(cfg.opts)

	d := report.Data{Version: Version(), Config: cfg.opts.Probe, Outcome: outcome, Limits: cfg.limits,
		Warmup: cfg.opts.Warmup, Cooldown: cfg.opts.Cooldown, Kubernetes: mentionsKubernetes(cfg.opts.Command)}
	switch cmd := outcome.Command; {
	case outcome.Interrupted != nil:
		d.Verdict, d.ExitCode = report.Interrupted, runner.ExitCodeFor(outcome.Interrupted)
	case cmd != nil && cmd.Failed():
		d.Verdict, d.ExitCode = report.CommandFailed, ExitCommandFailed
	case cmd != nil && !cmd.Started:
		d.Verdict, d.ExitCode = report.WarmupFailed, ExitWarmupFailed
	}
	if d.Verdict != report.WarmupFailed {
		d.Checks = gate.Evaluate(outcome.Summary, cfg.limits)
	}
	if cmd := outcome.Command; d.Verdict == "" && cmd != nil && cmd.Watched == 0 {
		// A run that saw nothing of the deploy cannot vouch for it.
		d.Checks = append(d.Checks, gate.Check{Name: "requests since the command started", Limit: "at least 1", Actual: "0"})
	}
	if d.Verdict == "" {
		d.Verdict, d.ExitCode = report.Pass, ExitPass
		if !gate.Passed(d.Checks) {
			d.Verdict, d.ExitCode = report.Fail, ExitLimitExceeded
		}
	}

	// Someone who waits for a stuck reader must be able to give up.
	written := make(chan int, 1)
	go func() { written <- writeReports(cfg, d, human, stderr, md, js) }()
	select {
	case exit := <-written:
		return exit
	case sig := <-signals:
		select {
		case exit := <-written:
			return exit
		case <-time.After(time.Second):
			return runner.ExitCodeFor(sig)
		}
	}
}

// writeReports writes the files first, so that a stuck terminal does not cost them.
func writeReports(cfg config, d report.Data, human, stderr io.Writer, md, js io.Writer) int {
	exit := d.ExitCode
	write := func(name string, w io.Writer, render func(io.Writer, report.Data) error) {
		if err := render(w, d); err != nil {
			fmt.Fprintf(stderr, "zdprobe: cannot write the %s report: %v\n", name, err)
			// Never turn a failed deploy check into a different failure.
			if exit == ExitPass {
				exit = ExitUsage
			}
		}
	}
	writeFile := func(name, path string, w io.Writer, render func(io.Writer, report.Data) error) {
		if path == "" {
			return
		}
		write(name, w, render)
		if f, ok := w.(*os.File); ok && isGone(f, path) {
			again, err := recreate(path)
			if err != nil {
				write(name, failing{err}, render)
				return
			}
			defer again.Close()
			fmt.Fprintf(stderr, "zdprobe: the %s report was moved or deleted during the run, so it was written again\n", name)
			write(name, again, render)
		}
	}
	writeFile("Markdown", cfg.reportMD, md, report.Markdown)
	writeFile("JSON", cfg.reportJS, js, report.JSON)
	write("terminal", human, report.Terminal)
	return exit
}

// isGone reports whether path no longer leads to f. Deploy scripts like to clean
// their working directory.
func isGone(f *os.File, path string) bool {
	was, err := f.Stat()
	if err != nil || !was.Mode().IsRegular() {
		return false
	}
	now, err := os.Stat(path)
	return err != nil || !os.SameFile(was, now)
}

func recreate(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, withoutPath(err)
	}
	f, err := os.Create(path)
	return f, withoutPath(err)
}

// withoutPath drops the path from an error, see flagError.
func withoutPath(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// failing is a writer that cannot write.
type failing struct{ err error }

func (f failing) Write([]byte) (int, error) { return 0, f.err }

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

func openReport(path string, stdout io.Writer) (io.WriteCloser, error) {
	switch path {
	case "":
		return nopCloser{io.Discard}, nil
	case "-":
		return nopCloser{stdout}, nil
	}
	f, err := os.Create(path)
	return f, withoutPath(err)
}

func sameFile(a, b io.Writer) bool {
	fa, okA := a.(*os.File)
	fb, okB := b.(*os.File)
	if !okA || !okB {
		return false
	}
	ia, errA := fa.Stat()
	ib, errB := fb.Stat()
	return errA == nil && errB == nil && ia.Mode().IsRegular() && os.SameFile(ia, ib)
}

// flagError rewrites an error of the flag package without the values it quotes.
// A small typo can put a token or a password where another value belongs, and
// CI logs are often public.
func flagError(fs *flag.FlagSet, err error) error {
	msg := err.Error()
	known := func(name string) bool { return fs.Lookup(name) != nil }
	if i := strings.LastIndex(msg, " for flag -"); i >= 0 {
		if name, _, _ := strings.Cut(msg[i+len(" for flag -"):], ":"); known(name) {
			hint := ""
			switch fs.Lookup(name).Value.(flag.Getter).Get().(type) {
			case http.Header:
				hint = `; want "Name: value"`
			case time.Duration:
				hint = "; want a number with a unit, such as 5s, 300ms or 2m"
			case int:
				hint = "; want a whole number"
			case float64:
				hint = "; want a number"
			}
			return fmt.Errorf("invalid value for --%s%s", name, hint)
		}
	}
	if name, ok := strings.CutPrefix(msg, "flag needs an argument: -"); ok && known(name) {
		return fmt.Errorf("--%s needs a value", name)
	}
	if name, ok := strings.CutPrefix(msg, "flag provided but not defined: -"); ok && isToken(name) {
		return fmt.Errorf("unknown flag --%s", name)
	}
	return errors.New("cannot read the flags; write each one as --name=value, with quotes around values that have spaces")
}

type headerFlag http.Header

func (h headerFlag) String() string { return "" }

func (h headerFlag) Set(s string) error {
	name, value, ok := strings.Cut(s, ":")
	name, value = strings.TrimSpace(name), strings.TrimSpace(value)
	// Do not echo the value, which may be a token.
	if !ok || !isToken(name) || strings.ContainsFunc(value, isControl) {
		return errors.New(`want "Name: value"`)
	}
	http.Header(h).Add(name, value)
	return nil
}

// Get implements flag.Getter.
func (h headerFlag) Get() any { return http.Header(h) }

// isToken checks for an RFC 9110 token, the grammar of methods and header names.
func isToken(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return r <= ' ' || r >= 0x7f || strings.ContainsRune("\"(),/:;<=>?@[\\]{}", r)
	})
}

func isControl(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }

type rawFlags struct {
	url, method, mode, expect, errorRate string
	header                               headerFlag
	rps                                  float64
	timeout, duration, warmup, cooldown  time.Duration
	connections                          int
	insecure                             bool
	maxP99, maxSecondP99                 time.Duration
	maxSecondErrors                      int
	reportMD, reportJSON                 string
}

func flags(raw *rawFlags) *flag.FlagSet {
	raw.header = headerFlag{}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&raw.url, "url", "", "`URL` to probe (required)")
	fs.StringVar(&raw.method, "method", "GET", "HTTP `method`")
	fs.Var(raw.header, "header", "request header as `\"Name: value\"`; repeat for more")
	fs.StringVar(&raw.expect, "expect-status", "2xx", "status `codes` that count as success, such as 2xx,304")
	fs.Float64Var(&raw.rps, "rps", 20, "requests per second in total, from 0.01 to 1000")
	fs.DurationVar(&raw.timeout, "timeout", 2*time.Second, "time limit for one request")
	fs.StringVar(&raw.mode, "connection-mode", "mixed", "keepalive (reuse connections), fresh (a new one each time) or mixed (half each)")
	fs.IntVar(&raw.connections, "connections", 5, "reused connections to spread requests over, so that more than one pod is watched")
	fs.BoolVar(&raw.insecure, "insecure", false, "do not verify TLS certificates")
	fs.DurationVar(&raw.duration, "duration", 30*time.Second, "how long to probe when there is no COMMAND")
	fs.DurationVar(&raw.warmup, "warmup", 5*time.Second, "how long to probe before COMMAND; 0 skips the health check")
	fs.DurationVar(&raw.cooldown, "cooldown", 10*time.Second, "how long to keep probing after COMMAND succeeds")
	fs.StringVar(&raw.errorRate, "max-error-rate", "0", "highest share of failed requests, as a `percentage` such as 0.1%")
	fs.DurationVar(&raw.maxP99, "max-p99", 0, "highest P99 latency over the whole run")
	fs.IntVar(&raw.maxSecondErrors, "max-second-errors", 0, "highest number of failed requests in any one second; needs --max-error-rate too")
	fs.DurationVar(&raw.maxSecondP99, "max-second-p99", 0, "highest P99 latency in any one second; catches short spikes that a long run dilutes")
	fs.StringVar(&raw.reportMD, "report-md", "", "write a Markdown report to `file`, or - for stdout")
	fs.StringVar(&raw.reportJSON, "report-json", "", "write a JSON report to `file`, or - for stdout")
	return fs
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, usage)
	var raw rawFlags
	fs := flags(&raw)
	fs.VisitAll(func(f *flag.Flag) {
		name, desc := flag.UnquoteUsage(f)
		if name != "" {
			name = " " + name
		}
		if !slices.Contains([]string{"", "0", "0s", "false"}, f.DefValue) {
			desc += " (default " + f.DefValue + ")"
		}
		fmt.Fprintf(w, "  --%s%s\n        %s\n", f.Name, name, desc)
	})
}

func parse(args []string) (config, error) {
	var cfg config
	var command []string
	hasCommand := false
	if i := slices.Index(args, "--"); i >= 0 {
		args, command, hasCommand = args[:i], args[i+1:], true
	}
	var raw rawFlags
	fs := flags(&raw)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cfg, err
		}
		return cfg, flagError(fs, err)
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	if fs.NArg() > 0 {
		if arg := strings.ToLower(fs.Arg(0)); strings.HasPrefix(arg, "http://") || strings.HasPrefix(arg, "https://") {
			return cfg, fmt.Errorf("argument %d is a URL without its flag; write --url URL", len(args)-fs.NArg()+1)
		}
		return cfg, fmt.Errorf("argument %d is not a flag; put the deploy command after --, and quotes around values that have spaces", len(args)-fs.NArg()+1)
	}
	if hasCommand && len(command) == 0 {
		return cfg, errors.New("no command after --")
	}
	if hasCommand && set["duration"] {
		return cfg, errors.New("--duration cannot be combined with a command, which sets the length itself; use --cooldown to probe longer")
	}
	if !hasCommand && (set["warmup"] || set["cooldown"]) {
		return cfg, errors.New("--warmup and --cooldown need a command after --")
	}
	if hasCommand {
		if err := runner.LookPath(command[0]); err != nil {
			return cfg, err
		}
	}

	if raw.url == "" {
		return cfg, errors.New("--url is required")
	}
	// Do not print the URL in these errors, because it may hold credentials.
	u, err := url.Parse(raw.url)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return cfg, errors.New("--url must be a full http:// or https:// URL")
	}
	header := http.Header(raw.header)
	if u.User != nil {
		// RoundTrip, unlike http.Client, ignores credentials in the URL.
		if header.Get("Authorization") == "" {
			password, _ := u.User.Password()
			req := http.Request{Header: header}
			req.SetBasicAuth(u.User.Username(), password)
		}
		u.User = nil
	}
	// Methods are case-sensitive, and servers reject "post".
	if upper := strings.ToUpper(raw.method); slices.Contains(standardMethods, upper) {
		raw.method = upper
	}
	if !isToken(raw.method) {
		return cfg, errors.New("--method is not a valid HTTP method")
	}
	if math.IsNaN(raw.rps) || raw.rps < 0.01 || raw.rps > 1000 {
		return cfg, errors.New("--rps must be between 0.01 and 1000; this is a probe, not a load test")
	}
	if raw.connections < 1 || raw.connections > 1000 {
		return cfg, errors.New("--connections must be between 1 and 1000")
	}
	if raw.timeout <= 0 || raw.timeout > time.Minute {
		return cfg, errors.New("--timeout must be above 0 and at most 1m")
	}
	if raw.rps*raw.timeout.Seconds() > probe.MaxInFlight {
		return cfg, fmt.Errorf("--rps times --timeout allows more than %d requests to be open at once, which could overload the service; lower one of them", probe.MaxInFlight)
	}
	if !hasCommand && raw.duration <= 0 {
		return cfg, errors.New("--duration must be above 0")
	}
	if raw.warmup < 0 || raw.cooldown < 0 {
		return cfg, errors.New("--warmup and --cooldown cannot be negative")
	}
	mode := probe.Mode(raw.mode)
	if !slices.Contains([]probe.Mode{probe.Keepalive, probe.Fresh, probe.Mixed}, mode) {
		return cfg, errors.New("--connection-mode must be keepalive, fresh or mixed")
	}
	expect, err := probe.ParseStatusSet(raw.expect)
	if err != nil {
		return cfg, fmt.Errorf("--expect-status: %w", err)
	}
	if cfg.limits.MaxErrorRate, err = parsePercent(raw.errorRate); err != nil {
		return cfg, fmt.Errorf("--max-error-rate: %w", err)
	}
	if set["max-p99"] {
		if raw.maxP99 <= 0 {
			return cfg, errors.New("--max-p99 must be above 0")
		}
		cfg.limits.MaxP99 = &raw.maxP99
	}
	if set["max-second-p99"] {
		if raw.maxSecondP99 <= 0 {
			return cfg, errors.New("--max-second-p99 must be above 0")
		}
		cfg.limits.MaxSecondP99 = &raw.maxSecondP99
	}
	if set["max-second-errors"] {
		if raw.maxSecondErrors < 0 {
			return cfg, errors.New("--max-second-errors cannot be negative")
		}
		if raw.maxSecondErrors > 0 && cfg.limits.MaxErrorRate == 0 {
			return cfg, errors.New("--max-second-errors allows nothing while --max-error-rate is 0, because every limit must hold; set both, for example --max-error-rate 10% --max-second-errors 25")
		}
		cfg.limits.MaxSecondErrors = &raw.maxSecondErrors
	}
	if raw.reportMD == "-" && raw.reportJSON == "-" {
		return cfg, errors.New("only one report can go to stdout")
	}

	cfg.reportMD, cfg.reportJS = raw.reportMD, raw.reportJSON
	cfg.opts = runner.Options{
		Probe: probe.Config{
			URL: u.String(), Method: raw.method, Header: header, UserAgent: "zdprobe/" + Version() + " (+https://github.com/kawaisumi/zero-downtime-probe)",
			RPS: raw.rps, Timeout: raw.timeout, Mode: mode, Connections: raw.connections, Insecure: raw.insecure, Expect: expect,
		},
		Duration: raw.duration, Command: command, Warmup: raw.warmup, Cooldown: raw.cooldown,
		MaxErrorRate: cfg.limits.MaxErrorRate, KillAfter: killAfter(os.Getenv(runner.KillAfterEnv)),
	}
	return cfg, nil
}

// killAfter is shorter for a zdprobe inside another one, which sets env.
func killAfter(env string) time.Duration {
	const normal = 10 * time.Second
	if d, err := time.ParseDuration(env); err == nil && d > 0 && d < normal {
		return d
	}
	return normal
}

var standardMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE"}

var kubernetesTool = regexp.MustCompile(`(^|[^A-Za-z0-9])(kubectl|helm3?|helmfile)([^A-Za-z0-9]|$)`)

// mentionsKubernetes guesses whether the command deploys to Kubernetes. Only a
// hint depends on it.
func mentionsKubernetes(command []string) bool {
	return slices.ContainsFunc(command, kubernetesTool.MatchString)
}

// parsePercent insists on a % sign: a bare 1 could mean 1% or 100%.
func parsePercent(s string) (float64, error) {
	if s == "0" {
		return 0, nil
	}
	num, ok := strings.CutSuffix(s, "%")
	v, err := strconv.ParseFloat(num, 64)
	if !ok || err != nil || math.IsNaN(v) || v < 0 || v > 100 {
		return 0, errors.New("want 0 or a percentage such as 0.1%")
	}
	return v / 100, nil
}

// Version is the release version, or the module version for go install.
func Version() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "dev"
}
