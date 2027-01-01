// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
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
	scope            string
	scopeConfirmed   bool
	startNote        string
	runCtx           context.Context
	deadlineExceeded bool
	kill             *os.File
	scopeKilled      bool
	mu               sync.Mutex
	done             chan struct{}
	killErr          error
}

func watchJob(ctx context.Context, cmd *exec.Cmd, cfg shimConfig, scope string) *jobProcess {
	job := newJobProcess(cmd, scope)
	job.runCtx = ctx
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
	return &jobProcess{Cmd: cmd, runCtx: context.Background(), scope: scope, done: make(chan struct{})}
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
		// A forced end can precede the start append and its lock wait.
		runErr := job.runCtx.Err()
		job.deadlineExceeded = errors.Is(runErr, context.DeadlineExceeded)
		if force || runErr != nil {
			job.killErr = job.force()
		}
		close(job.done)
		return job.killErr
	}
}

func (job *jobProcess) waitUncollected() error {
	if job.ProcessState != nil {
		return nil
	}
	err := awaitExitUncollected(job.Process.Pid)
	return errors.Join(err, job.finish(err != nil))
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

var openJobScopeKill = openScopeKill

func (job *jobProcess) confirmScope(runner string) error {
	if job.scope == "" {
		return nil
	}
	if err := confirmJobScope(job.Process.Pid, job.scope, runner); err != nil {
		return err
	}
	job.scopeConfirmed = true
	job.mu.Lock()
	var err error
	job.kill, err = openJobScopeKill(job.Process.Pid, job.scope)
	job.mu.Unlock()
	if err == nil {
		return nil
	}
	// Check once after the failed open, while the unreaped pid still
	// identifies the leader. A stop can remove the scope during the open.
	gone, checkErr := processGone(job.Process.Pid)
	if gone {
		return errors.Join(errGuardStartUnknown, err)
	}
	// No release was sent. Only a forced end proves the leader did not
	// exit on its own between the check and the kill.
	killErr := killAndCollect(job, nil)
	if checkErr == nil && killErr == nil && job.killed() {
		return noChild{err}
	}
	return errors.Join(errGuardStartUnknown, err, checkErr, killErr)
}

func (job *jobProcess) killed() bool {
	if job.ProcessState == nil {
		return false
	}
	status, ok := job.ProcessState.Sys().(syscall.WaitStatus)
	return ok && status.Signal() == syscall.SIGKILL
}

// A failed control open may have already collected the leader to tell
// a forced kill from an independent exit. Never signal that pid again.
func (job *jobProcess) abortStart(cause error) error {
	if job.ProcessState != nil {
		return cause
	}
	return killAndCollect(job, cause)
}

type noChild struct{ error }

func (e noChild) Unwrap() error { return e.error }

// A nonempty start time commits the shim to recording a run. Even on
// refusal the caller owns scope cleanup and the output pipe.
func startConfirmedJob(ctx context.Context, cfg shimConfig, command jobCommand, log *rotatingLog) (*jobOutput, *jobProcess, string, error) {
	// #nosec G204 -- job command comes from validated operator config and is
	// executed as argv without a shell.
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the command comes from the checked operator configuration and runs without a shell
	cmd := exec.CommandContext(ctx, command.Argv[0], command.Argv[1:]...) // nosemgrep: go_subproc_rule-subproc -- the command comes from the checked operator configuration and runs without a shell
	cmd.Env = command.Env
	job := watchJob(ctx, cmd, cfg, command.Scope)
	out, pipeW, err := startJobOutput(log)
	if err != nil {
		return nil, job, "", err
	}
	cmd.Stdout, cmd.Stderr = pipeW, pipeW
	prepareProcess(cmd, command.Scope != "")
	started, err := launchJob(job, cfg, command)
	closeErr := pipeW.Close()
	_, refused := errors.AsType[noChild](err)
	if job.scopeConfirmed && !refused {
		if errors.Is(err, errGuardStartUnknown) {
			job.startNote = eventLine(fmt.Errorf("%w, this run counts as started", err))
			err = job.finish(true)
		}
		return out, job, started, errors.Join(err, closeErr)
	}
	if err = errors.Join(err, closeErr); err != nil {
		if cmd.Process != nil {
			return out, job, "", job.abortStart(err)
		}
		return out, job, "", fmt.Errorf("job-shim: start %s: %w", cfg.Command[0], err)
	}
	return out, job, started, nil
}

func launchJob(cmd *jobProcess, cfg shimConfig, command jobCommand) (string, error) {
	ticks, err := shimStartTicks(os.Getpid())
	if err != nil {
		return "", noChild{fmt.Errorf("job-shim: read shim start time: %w", err)}
	}
	var started string
	publish := func() error {
		started = time.Now().UTC().Format(time.RFC3339Nano)
		if err := writeRecord(cfg, cmd.Process.Pid, started, command.Scope, ticks); err != nil {
			return err
		}
		return cmd.confirmScope(command.Argv[0])
	}
	if command.Scope != "" {
		err = startScopedJob(cmd.Cmd, publish)
	} else if err = cmd.Start(); err == nil {
		err = publish()
	}
	return started, err
}
