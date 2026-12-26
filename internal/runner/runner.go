// Package runner ties the probe to a fixed duration or to a deploy command.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

	Stdout, Stderr io.Writer // for Command
	Logf           func(format string, args ...any)
	// Signals carries interrupts for this process.
	Signals <-chan os.Signal
	// KillAfter is how long an interrupted Command may take to exit.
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
	Name            string
	Started         bool // false when the warmup failed, so the command never ran
	StartAt, EndAt  time.Duration
	ExitCode        int // -1 when a signal ended the command
	StartError      string
	KilledByTimeout bool
}

// Failed reports whether the command ran and did not succeed.
func (c *Command) Failed() bool { return c.Started && c.ExitCode != 0 || c.StartError != "" }

// Run does the whole run and returns once all goroutines have ended.
func Run(opts Options) Outcome {
	stopCtx, stop := context.WithCancel(context.Background())
	abortCtx, abort := context.WithCancel(context.Background())
	defer stop()
	defer abort()

	var rec metrics.Recorder
	out := Outcome{Start: time.Now()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		probe.Run(stopCtx, abortCtx, opts.Probe, out.Start, rec.Add)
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
		if wait(opts.Warmup) && warmupOK(&rec, opts) {
			runCommand(&out, opts)
			if out.Interrupted == nil && !out.Command.Failed() {
				opts.Logf("command succeeded, probing for another %s", opts.Cooldown)
				wait(opts.Cooldown)
			}
		}
	}

	stop()
	if out.Interrupted != nil {
		// Do not make the user wait for slow requests after Ctrl-C.
		abort()
	}
	<-done
	out.Elapsed = time.Since(out.Start)
	out.Summary = rec.Summarize()
	return out
}

// warmupOK checks that the service is healthy before the deploy. Without it, a
// wrong URL would look like downtime caused by the deploy.
func warmupOK(rec *metrics.Recorder, opts Options) bool {
	if opts.Warmup == 0 {
		return true
	}
	s := rec.Summarize()
	if s.Requests == 0 {
		opts.Logf("no request finished during the %s warmup, so the command was not run", opts.Warmup)
		return false
	}
	if s.ErrorRate() > opts.MaxErrorRate {
		top := s.Causes[0]
		opts.Logf("the service is already failing before the deploy (%d of %d requests, mostly %s: %s), so the command was not run",
			s.Errors, s.Requests, top.Class, top.Detail)
		return false
	}
	opts.Logf("warmup is healthy (%d requests, P99 %s), starting the command", s.Requests, gate.Millis(s.Latency.P99))
	return true
}

func runCommand(out *Outcome, opts Options) {
	c := out.Command
	cmd := exec.Command(opts.Command[0], opts.Command[1:]...)
	cmd.Stdout, cmd.Stderr = opts.Stdout, opts.Stderr
	// A background process that keeps the output open must not hang the run.
	cmd.WaitDelay = 2 * time.Second
	isolate(cmd)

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
	var kill <-chan time.Time
	for waiting := true; waiting; {
		select {
		case err = <-exited:
			waiting = false
		case sig := <-opts.Signals:
			if out.Interrupted != nil {
				killTree(cmd)
				continue
			}
			out.Interrupted = sig
			opts.Logf("got %s, passing it to the command", sig)
			forward(cmd, sig)
			t := time.NewTimer(opts.KillAfter)
			defer t.Stop()
			kill = t.C
		case <-kill:
			opts.Logf("the command did not exit within %s, killing it", opts.KillAfter)
			c.KilledByTimeout = true
			killTree(cmd)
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
		return fmt.Errorf("command: %w", err)
	}
	return nil
}
