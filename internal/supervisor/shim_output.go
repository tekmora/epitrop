package supervisor

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

var shimLogTimeout = 2 * time.Second

type jobLogTimeout struct{ path string }

func (e *jobLogTimeout) Error() string {
	return fmt.Sprintf("job-shim: timed out waiting for job log %s", e.path)
}

func (l *rotatingLog) run(op func(*rotatingLog) error) error {
	done := make(chan error, 1)
	go func() { done <- op(l) }()
	return l.wait(done)
}

// Only the shim waits here. The running job keeps back pressure from the
// copier. A timed-out operation can still finish, so its result is buffered.
func (l *rotatingLog) wait(done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-time.After(shimLogTimeout):
		l.blocked.Store(true)
		return &jobLogTimeout{l.path}
	}
}

type jobOutput struct {
	log     *rotatingLog
	pipeR   *os.File
	done    chan error
	once    sync.Once
	readErr error
}

func startJobOutput(log *rotatingLog) (*jobOutput, *os.File, error) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("job-shim: pipe job output: %w", err)
	}
	out := &jobOutput{
		log:   log,
		pipeR: pipeR,
		done:  make(chan error, 1),
	}
	go func() {
		out.done <- copyJobLines(pipeR, log)
	}()
	return out, pipeW, nil
}

func shimDrainTimeout(graceSeconds int) time.Duration {
	if graceSeconds < 1 {
		return time.Second
	}
	return time.Duration(graceSeconds) * time.Second
}

func (o *jobOutput) drain(timeout time.Duration) error {
	if o == nil {
		return nil
	}
	o.once.Do(func() {
		select {
		case o.readErr = <-o.done:
			closeJobPipe(o.pipeR)
		case <-time.After(timeout):
			// Closing the read end interrupts a pending read, but the
			// copier may already be inside a log write.
			closeJobPipe(o.pipeR)
			o.readErr = o.log.wait(o.done)
		}
	})
	return o.readErr
}

func (o *jobOutput) abort() error {
	return o.drain(0)
}

func closeJobPipe(pipeR *os.File) {
	if err := pipeR.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		fmt.Fprintf(os.Stderr, "Error: close job pipe: %v\n", err)
	}
}
