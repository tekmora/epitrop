// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"time"
)

var (
	errGuardRefused      = errors.New("guard did not confirm child start: no child started (see the job log for the guard's reason)")
	errGuardStartUnknown = errors.New("guard did not confirm child start")
)

// Serialize cancellation and collection while the unreaped leader still
// pins the process group. WaitDelay would kill the guard alone.
type jobProcess struct {
	*exec.Cmd
	scope       string
	kill        *os.File
	scopeKilled bool
	mu          sync.Mutex
	done        chan struct{}
	killErr     error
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
			job.killErr = job.force()
		}
		close(job.done)
		return job.killErr
	}
}

func (job *jobProcess) waitUncollected(ctx context.Context) error {
	err := awaitExitUncollected(job.Process.Pid)
	return errors.Join(err, job.finish(ctx.Err() != nil || err != nil))
}

// Only this shim owns the uncollected process. A successful group kill
// can reach just the descendants if the child moved after getpgid.
func (job *jobProcess) force() error {
	var scopeErr error
	if job.kill != nil {
		scopeErr = killScope(job.kill)
		if scopeErr == nil {
			job.scopeKilled = true
			return nil
		}
	}
	groupErr := killStartedProcessGroup(job.Process.Pid)
	if job.Process.Pid <= 1 {
		return errors.Join(scopeErr, groupErr)
	}
	if err := job.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return errors.Join(scopeErr, groupErr, err)
	}
	return nil
}

func (job *jobProcess) confirmScope(runner string) error {
	if job.scope == "" {
		return nil
	}
	if err := confirmJobScope(job.Process.Pid, job.scope, runner); err != nil {
		return err
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	var err error
	job.kill, err = openScopeKill(job.Process.Pid, job.scope)
	return err
}
