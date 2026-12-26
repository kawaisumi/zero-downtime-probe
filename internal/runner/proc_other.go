//go:build !unix

package runner

import (
	"os"
	"os/exec"
)

type group struct{ cmd *exec.Cmd }

func newGroup(cmd *exec.Cmd) *group { return &group{cmd} }

// On Windows, Ctrl-C reaches the whole console group without our help.
func (g *group) signal(os.Signal) {}

func (g *group) kill() { _ = g.cmd.Process.Kill() }
