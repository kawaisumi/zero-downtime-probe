// Package runner ties the probe to a fixed duration or to a deploy command.
package runner

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kawaisumi/zero-downtime-probe/internal/gate"
	"github.com/kawaisumi/zero-downtime-probe/internal/metrics"
	"github.com/kawaisumi/zero-downtime-probe/internal/probe"
)

// Options describes one run.
type Options struct {
	Probe    probe.Config
	Duration time.Duration // used when Command is empty

	Command      []string
	Warmup       time.Duration // probing before Command starts
	Cooldown     time.Duration // probing after Command succeeds
	MaxErrorRate float64       // limit for the warmup

	Stdin          io.Reader // for Command
	Stdout, Stderr io.Writer // for Command
	Logf           func(format string, args ...any)
	// Signals carries interrupts for this process.
	Signals <-chan os.Signal
	// KillAfter is how long an interrupted Command may take to exit. After a
	// second signal it is a fifth of that.
	KillAfter time.Duration
}

// Outcome is what happened. Offsets count from Start.
type Outcome struct {
	Start       time.Time
	Elapsed     time.Duration
	Summary     metrics.Summary
	Command     *Command // nil when there is no command
	Interrupted os.Signal
}

// Command describes the wrapped command.
type Command struct {
	// Name is the program only. Arguments often hold secrets, and reports get
	// pasted into pull requests.
	Name           string
	Started        bool // false when the warmup failed, so the command never ran
	StartAt, EndAt time.Duration
	ExitCode       int // -1 when a signal ended the command
	StartError     string
	// Watched is how many requests were sent from the start of the command on.
	Watched         int
	KilledByTimeout bool
}

// KillAfterEnv tells a zdprobe inside the command how long it has to stop its own
// command. It must be done before the outer one kills it, because then nobody is
// left to stop the innermost command.
const KillAfterEnv = "ZDPROBE_KILL_AFTER"

// Failed reports whether the command ran and did not succeed.
func (c *Command) Failed() bool { return c.Started && c.ExitCode != 0 || c.StartError != "" }

// Run does the whole run and returns once all goroutines have ended.
func Run(opts Options) Outcome {
	stopCtx, stop := context.WithCancel(context.Background())
	abortCtx, abort := context.WithCancel(context.Background())
	defer stop()
	defer abort()

	var rec metrics.Recorder
	var warm atomic.Int64 // finished requests that were due during the warmup
	var commandStart atomic.Int64
	commandStart.Store(math.MaxInt64)
	var watched atomic.Int64 // requests sent since commandStart
	opts.Logf = patient(opts.Logf)
	if len(opts.Command) == 0 {
		opts.Probe.Length = opts.Duration
		opts.Logf("probing for %s at %g requests/s", opts.Duration, opts.Probe.RPS)
	} else if opts.Warmup > 0 {
		opts.Logf("checking the service for %s at %g requests/s before the command", opts.Warmup, opts.Probe.RPS)
	}
	firstFailure, announced := announce(opts.Logf)
	out := Outcome{Start: time.Now()} // after printing, which can take a while
	done := make(chan struct{})
	go func() {
		defer close(done)
		probe.Run(stopCtx, abortCtx, opts.Probe, out.Start, func(res probe.Result) {
			rec.Add(res)
			if res.Class != probe.OK {
				firstFailure(res)
			}
			if res.Offset < opts.Warmup {
				warm.Add(1)
			}
			if int64(res.Offset) >= commandStart.Load() && res.Class != probe.Dropped {
				watched.Add(1)
			}
		})
	}()

	// wait returns false when a signal cut it short.
	wait := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return true
		case out.Interrupted = <-opts.Signals:
			return false
		}
	}

	if len(opts.Command) == 0 {
		wait(opts.Duration)
	} else {
		out.Command = &Command{Name: filepath.Base(opts.Command[0])}
		if wait(opts.Warmup) && waitForWarmup(&warm, opts, wait) && warmupOK(&rec, opts) {
			commandStart.Store(int64(time.Since(out.Start)))
			runCommand(&out, opts)
			if out.Interrupted == nil && !out.Command.Failed() {
				opts.Logf("command succeeded, probing for another %s", opts.Cooldown)
				wait(opts.Cooldown)
			}
		}
	}

	stop()
	// Let slow requests finish, unless the user has pressed or presses Ctrl-C.
	if out.Interrupted == nil {
		select {
		case <-done:
		case out.Interrupted = <-opts.Signals:
		}
	}
	if out.Interrupted != nil {
		abort()
	}
	<-done
	out.Elapsed = time.Since(out.Start)
	announced()
	out.Summary = rec.Summarize()
	if out.Command != nil {
		out.Command.Watched = int(watched.Load())
	}
	return out
}

// patient prints in order, but waits for each line only for a while. A reader of
// our output that is stuck must not keep signals from ending the run.
func patient(logf func(string, ...any)) func(string, ...any) {
	var mu sync.Mutex
	last := make(chan struct{})
	close(last)
	return func(format string, args ...any) {
		printed := make(chan struct{})
		mu.Lock()
		before := last
		last = printed
		mu.Unlock()
		go func() {
			defer close(printed)
			<-before
			logf(format, args...)
		}()
		select {
		case <-printed:
		case <-time.After(time.Second):
		}
	}
}

// announce returns a function that prints the first failure it is given, and one
// that waits for that. Whoever watches a long deploy should not learn at the end
// that it broke in the first second.
//
// Printing has its own goroutine and wait gives up after a while, because the
// reader of our output may be stuck. That must hold up neither the requests nor
// the signals for the command.
func announce(logf func(string, ...any)) (failed func(probe.Result), wait func()) {
	var once sync.Once
	printed := make(chan struct{})
	failed = func(res probe.Result) {
		once.Do(func() {
			go func() {
				defer close(printed)
				logf("first failure, in second %d: %s (%s). The report will list all of them", int(res.Offset/time.Second), res.Class, res.Detail)
			}()
		})
	}
	wait = func() {
		once.Do(func() { close(printed) })
		select {
		case <-printed:
		case <-time.After(time.Second):
		}
	}
	return failed, wait
}

// waitForWarmup waits for the requests that were due during the warmup, so that
// ones that hang count too. It returns false when interrupted.
func waitForWarmup(warm *atomic.Int64, opts Options, wait func(time.Duration) bool) bool {
	want := opts.Probe.DueBefore(opts.Warmup)
	// Every request ends within the timeout, and the extra second is for a slow
	// machine. warmupOK decides what the results mean.
	deadline := time.Now().Add(opts.Probe.Timeout + time.Second)
	for int(warm.Load()) < want && time.Now().Before(deadline) {
		if !wait(10 * time.Millisecond) {
			return false
		}
	}
	return true
}

// DeployAnyway is the way out when the deploy is meant to repair the service.
const DeployAnyway = "To deploy anyway, for example to repair the service, add --warmup 0"

// warmupOK checks that the service is healthy before the deploy. Without it, a
// wrong URL would look like downtime caused by the deploy.
func warmupOK(rec *metrics.Recorder, opts Options) bool {
	if opts.Warmup == 0 {
		return true
	}
	s := rec.Summarize()
	if s.Requests == 0 {
		opts.Logf("no request finished during the %s warmup, so the command was not run. %s", opts.Warmup, DeployAnyway)
		return false
	}
	if s.ErrorRate() > opts.MaxErrorRate && s.OnlyDropped() {
		opts.Logf("this machine could not send %d of %d requests, so the state of the service is unknown and the command was not run", s.Errors, s.Requests)
		return false
	}
	if s.ErrorRate() > opts.MaxErrorRate {
		top := s.Causes[0]
		opts.Logf("the service is already failing before the deploy (%d of %d requests, mostly %s: %s), so the command was not run. %s",
			s.Errors, s.Requests, top.Class, top.Detail, DeployAnyway)
		return false
	}
	opts.Logf("warmup is healthy (%d requests, P99 %s), starting the command", s.Requests, gate.Millis(s.Latency.P99))
	return true
}

func runCommand(out *Outcome, opts Options) {
	c := out.Command
	cmd := exec.Command(opts.Command[0], opts.Command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = opts.Stdin, opts.Stdout, opts.Stderr
	// A background process that keeps the output open must not hang the run.
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = append(os.Environ(), KillAfterEnv+"="+(opts.KillAfter*7/10).String())
	group := newGroup(cmd)

	c.StartAt = time.Since(out.Start)
	if err := cmd.Start(); err != nil {
		c.StartError, c.EndAt = err.Error(), c.StartAt
		opts.Logf("cannot start the command: %v", err)
		return
	}
	c.Started = true
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	var err error
	// Every signal goes on to the command, but only the first two set a deadline.
	// Killing it at once would leave no time to stop what it started itself.
	kill := time.NewTimer(time.Hour)
	kill.Stop()
	defer kill.Stop()
	signals := 0
	for waiting := true; waiting; {
		select {
		case err = <-exited:
			waiting = false
		case sig := <-opts.Signals:
			group.signal(sig) // before anything that could fail, such as output
			switch signals++; signals {
			case 1:
				out.Interrupted = sig
				kill.Reset(opts.KillAfter)
				opts.Logf("got %s, passed it to the command", sig)
			case 2:
				kill.Reset(opts.KillAfter / 5)
			}
		case <-kill.C:
			group.kill()
			opts.Logf("the command did not exit in time, so it was killed")
			c.KilledByTimeout = true
		}
	}
	c.EndAt = time.Since(out.Start)
	c.ExitCode = cmd.ProcessState.ExitCode()
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) && out.Interrupted == nil {
		opts.Logf("the command failed: %v", err)
	}
}

// ExitCodeFor returns the shell's exit code for a signal.
func ExitCodeFor(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 130
}

// LookPath checks that the command exists, so a typo fails before the warmup.
func LookPath(name string) error {
	if _, err := exec.LookPath(name); err != nil {
		// The name could be a secret, as in "-- TOKEN=abc ./deploy.sh".
		return errors.New("the program after -- was not found or cannot be run; to use shell syntax, write -- sh -c '...'")
	}
	return nil
}
