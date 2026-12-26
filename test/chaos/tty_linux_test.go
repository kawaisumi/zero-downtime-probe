package chaos

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func openPTY(t *testing.T) (ptmx, tty *os.File) {
	t.Helper()
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no pseudo terminals here")
	}
	t.Cleanup(func() { ptmx.Close() })
	var unlock, n int32
	for req, arg := range map[uintptr]*int32{syscall.TIOCSPTLCK: &unlock, syscall.TIOCGPTN: &n} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), req, uintptr(unsafe.Pointer(arg))); errno != 0 {
			t.Fatal(errno)
		}
	}
	tty, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tty.Close() })
	return ptmx, tty
}

// A deploy command may ask for a password, as sudo does. In its own process
// group the kernel would suspend it, and the run would hang.
func TestCommandCanAskOnTheTerminal(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "zdprobe")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/zdprobe").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	url := serve(t, ok)

	start := func(script string) (*exec.Cmd, *os.File, *syncBuffer, chan struct{}) {
		ptmx, tty := openPTY(t)
		cmd := exec.Command(bin, "run", "--url", url, "--warmup", "200ms", "--cooldown", "0", "--", "sh", "-c", script)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		tty.Close()
		out, done := &syncBuffer{}, make(chan struct{})
		go func() { io.Copy(out, ptmx); close(done) }()
		kill := time.AfterFunc(15*time.Second, func() { cmd.Process.Kill() })
		t.Cleanup(func() { kill.Stop() })
		return cmd, ptmx, out, done
	}

	cmd, ptmx, out, done := start(`read x </dev/tty; echo "got $x"`)
	time.Sleep(time.Second)
	io.WriteString(ptmx, "secret\n")
	err := cmd.Wait()
	<-done
	if err != nil || !strings.Contains(out.String(), "got secret") {
		t.Fatalf("the command could not read the terminal: %v\n%s", err, out)
	}

	// Ctrl-C reaches the command once, straight from the terminal.
	cmd, ptmx, out, done = start(`trap 'echo caught; sleep 0.3; exit 0' INT; while :; do sleep 0.05; done`)
	time.Sleep(time.Second)
	ptmx.Write([]byte{3})
	cmd.Wait()
	<-done
	if code := cmd.ProcessState.ExitCode(); code != 130 {
		t.Errorf("exit code = %d, want 130\n%s", code, out)
	}
	if n := bytes.Count([]byte(out.String()), []byte("caught")); n != 1 {
		t.Errorf("the command got %d interrupts, want 1\n%s", n, out)
	}
}
