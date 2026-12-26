//go:build !unix

package runner

import (
	"os"
	"os/exec"
)

// On Windows, Ctrl-C reaches the whole console group without our help.
func isolate(*exec.Cmd) {}

func forward(*exec.Cmd, os.Signal) {}

func killTree(cmd *exec.Cmd) { _ = cmd.Process.Kill() }
