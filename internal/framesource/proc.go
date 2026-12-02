package framesource

import (
	"io"
	"os/exec"
	"time"
)

// DefaultStopTimeout is the maximum time wardreel waits for a child process
// (including snapshot runs) to exit cleanly before forcefully killing it.
const DefaultStopTimeout = 2 * time.Second

// StopProcess signals a child process to exit by closing stdin (if non-nil),
// waits up to timeout (defaulting to DefaultStopTimeout if <= 0) for it to
// terminate, and forcefully kills it if it is still running.
//
// If waitCh is non-nil, StopProcess reads the child's exit result from it
// (allowing a supervisor goroutine to own cmd.Wait()). Callers passing a
// waitCh must ensure it delivers exactly one value when the child exits, as
// StopProcess receives from waitCh once and blocks on it after killing the
// child. If waitCh is nil, StopProcess calls cmd.Wait() in a goroutine
// internally.
func StopProcess(cmd *exec.Cmd, stdin io.Closer, waitCh <-chan error, timeout time.Duration) error {
	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd == nil || (cmd.Process == nil && waitCh == nil) {
		return nil
	}
	if timeout <= 0 {
		timeout = DefaultStopTimeout
	}

	if waitCh == nil {
		ch := make(chan error, 1)
		go func() {
			ch <- cmd.Wait()
		}()
		waitCh = ch
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case err := <-waitCh:
		return err
	case <-timer.C:
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return <-waitCh
	}
}
