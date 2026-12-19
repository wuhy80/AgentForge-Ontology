package execution

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"time"
)

// The fixed Python wrapper acknowledges startup before reading stdin. Only
// this first byte is protocol framing. The remaining stdout stays capped.
type pythonStartupOutput struct {
	output io.Writer
	ready  chan bool
}

func (w *pythonStartupOutput) Write(p []byte) (int, error) {
	if w.ready == nil || len(p) == 0 {
		return w.output.Write(p)
	}
	w.ready <- p[0] == 0x06
	w.ready = nil
	n, err := w.output.Write(p[1:])
	return n + 1, err
}

var (
	errPythonStartup = errors.New("Python startup not confirmed")
	errPythonStalled = errors.New("Python not ready before input")
)

// Only a timeout before touching stdin permits a replacement. Waiting for
// process exit here also synchronizes access to both output buffers.
func startPython(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd, payload []byte, wait time.Duration) error {
	ready := make(chan bool, 1)
	cmd.Stdout = &pythonStartupOutput{output: cmd.Stdout, ready: ready}
	input, err := cmd.StdinPipe()
	if err != nil {
		return errPythonStartup
	}
	defer input.Close()
	endAck := startJobStage(ctx, stagePythonAck)
	if err := cmd.Start(); err != nil {
		return errPythonStartup
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var timeout <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-done:
		return errPythonStartup
	case <-ctx.Done():
		cancel()
		<-done
		return ctx.Err()
	case <-timeout:
		cancel()
		<-done
		// If output and timeout raced, prefer refusing a late or
		// malformed acknowledgement to replacing the container.
		select {
		case <-ready:
			return errPythonStartup
		default:
			return errPythonStalled
		}
	case ok := <-ready:
		if !ok || ctx.Err() != nil {
			cancel()
			<-done
			return errPythonStartup
		}
		endAck()
	}
	if _, err = input.Write(payload); err != nil {
		cancel()
	}
	input.Close()
	exit := <-done
	if err != nil {
		// A partial write must not be classified as a retryable startup failure.
		return err
	}
	return exit
}
