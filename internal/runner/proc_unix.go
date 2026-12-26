//go:build unix

package runner

import (
	"os"
	"os/exec"
	"syscall"
)

// group is the command and, when it is isolated, all of its children.
type group struct {
	cmd      *exec.Cmd
	isolated bool
}

// newGroup decides how the command shares signals with this process.
//
// Without a terminal, as in CI, it gets its own process group, so that signals
// and kills reach its children too. With a terminal it must stay in ours, or
// the kernel would suspend it as soon as it asked for a password.
func newGroup(cmd *exec.Cmd) *group {
	g := &group{cmd: cmd, isolated: true}
	if tty, err := os.Open("/dev/tty"); err == nil {
		tty.Close()
		g.isolated = false
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: g.isolated}
	return g
}

func (g *group) signal(sig os.Signal) {
	if g.isolated {
		if s, ok := sig.(syscall.Signal); ok {
			_ = syscall.Kill(-g.cmd.Process.Pid, s)
		}
		return
	}
	// Ctrl-C in a terminal has already reached the command. Tools such as Helm
	// take a second interrupt as "quit now", so do not send another.
	if sig != os.Interrupt {
		_ = g.cmd.Process.Signal(sig)
	}
}

func (g *group) kill() {
	if g.isolated {
		_ = syscall.Kill(-g.cmd.Process.Pid, syscall.SIGKILL)
		return
	}
	_ = g.cmd.Process.Kill()
}
