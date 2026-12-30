// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"time"
)

// Serialize cancellation and collection while the unreaped leader still
// pins the process group. WaitDelay would kill the guard alone.
type jobProcess struct {
	*exec.Cmd
	scope   string
	mu      sync.Mutex
	done    chan struct{}
	killErr error
}

func watchJob(cmd *exec.Cmd, cfg shimConfig, scope string) *jobProcess {
	job := newJobProcess(cmd, scope)
	cmd.Cancel = func() error {
		if cfg.StopGraceSeconds == 0 {
			return job.finish(true)
		}
		err := job.signal(cfg.StopSignal)
		select {
		case <-job.done:
			return err
		case <-time.After(time.Duration(cfg.StopGraceSeconds) * time.Second):
			return errors.Join(err, job.finish(true))
		}
	}
	return job
}

func newJobProcess(cmd *exec.Cmd, scope string) *jobProcess {
	return &jobProcess{Cmd: cmd, scope: scope, done: make(chan struct{})}
}

func (job *jobProcess) signal(name string) error {
	job.mu.Lock()
	defer job.mu.Unlock()
	select {
	case <-job.done:
		return nil
	default:
		return signalStartedProcessGroup(job.Process.Pid, name)
	}
}

// Both the watcher and the collector may request a kill. The first call
// ends the grace wait and the last sees the same result before Wait.
func (job *jobProcess) finish(force bool) error {
	job.mu.Lock()
	defer job.mu.Unlock()
	select {
	case <-job.done:
		return job.killErr
	default:
		if force {
			job.killErr = forceJob(job.Process.Pid, job.scope)
		}
		close(job.done)
		return job.killErr
	}
}

func (job *jobProcess) waitUncollected(ctx context.Context) error {
	err := awaitExitUncollected(job.Process.Pid)
	return errors.Join(err, job.finish(ctx.Err() != nil || err != nil))
}
