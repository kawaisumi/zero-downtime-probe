package probe

import (
	"net"
	"os"
	"syscall"
	"testing"
)

// Running out of local resources must not send people hunting in their cluster.
func TestLocalLimitsAreNotBlamedOnTheServer(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EMFILE, syscall.EADDRNOTAVAIL} {
		err := &net.OpError{Op: "dial", Err: os.NewSyscallError("socket", errno)}
		if class, _ := classifyError(err, false, false); class != Dropped {
			t.Errorf("%v is classified as %s, want %s", errno, class, Dropped)
		}
	}
}
