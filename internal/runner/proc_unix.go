//go:build unix

package runner

import (
	"os"
	"os/exec"
	"syscall"
)

// isolate gives the command its own process group. Otherwise Ctrl-C would reach
// it twice, from the terminal and from forward, and tools such as Helm take a
// second interrupt as "quit now".
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func forward(cmd *exec.Cmd, sig os.Signal) {
	if s, ok := sig.(syscall.Signal); ok {
		_ = syscall.Kill(-cmd.Process.Pid, s)
	}
}

func killTree(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
