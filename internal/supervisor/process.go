package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"time"

	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
)

func (s *Supervisor) shimCmd(ctx context.Context, job config.JobConfig) *exec.Cmd {
	return s.shimCmdFor(ctx, job, false, nil)
}

func (s *Supervisor) shimCmdFor(ctx context.Context, job config.JobConfig, unlessStopped bool, expected *eventlog.Job) *exec.Cmd {
	rot := config.NormalizeLogRotation(job.LogRotation)
	args := make([]string, 0, len(s.shimCommand)+len(job.Command)+23)
	args = append(args, s.shimCommand[1:]...)
	args = append(args,
		"__job-shim",
		"--event-log-dir", s.cfg.EventLog.Dir,
		"--event-log-lock-timeout-seconds", strconv.Itoa(s.cfg.EventLog.LockTimeoutSeconds),
		"--event-log-max-replay-records", strconv.Itoa(s.cfg.EventLog.MaxReplayRecords),
		"--signing-key", s.cfg.EventLog.SigningKeyPath,
		"--name", job.Name,
		"--lock", s.lockPath(job.Name),
		"--record", s.recordPath(job.Name),
		"--log", job.LogPath,
		"--log-max-bytes", strconv.Itoa(rot.MaxBytes),
		"--log-keep-files", strconv.Itoa(rot.KeepFiles),
		"--max-runtime-seconds", strconv.Itoa(job.MaxRuntimeSeconds),
		"--stop-signal", job.Stop.Signal,
		"--stop-grace-seconds", strconv.Itoa(job.Stop.GraceSeconds),
	)
	if unlessStopped {
		args = append(args, "--unless-stopped")
		if expected != nil {
			args = append(args, "--check-generation", "--expected-since", expected.Since, "--expected-shim-pid", strconv.Itoa(expected.ShimPID))
		}
	}
	args = append(args, sandboxFlagArgs(job.Sandbox)...)
	args = append(args, "--")
	args = append(args, job.Command...)
	// #nosec G204 G702 -- the shim path is this executable by default, and job
	// command arguments are passed as argv after "--"; no shell is invoked.
	cmd := exec.CommandContext(ctx, s.shimCommand[0], args...)
	cmd.Cancel = nil
	return cmd
}

// Scope cleanup holds the job lock. The last systemctl call can spend its
// WaitDelay closing pipes after the cleanup context expires.
const (
	scopeCleanupTimeout   = 4 * time.Second
	scopeCommandWaitDelay = 250 * time.Millisecond
	scopeCleanupPolls     = int((scopeCleanupTimeout + scopeCommandWaitDelay + startPollInterval - 1) / startPollInterval)
	maxStopTargetPolls    = int((shimReplayTimeout+2*time.Second)/startPollInterval) + scopeCleanupPolls
)

const barePostKillPolls = maxStatusPolls + scopeCleanupPolls

// A stop can hold the job lock through scope cleanup and the event-log lock wait.
func shimLockPolls(seconds int) int {
	wait := time.Duration(seconds) * time.Second
	if seconds == 0 {
		wait = eventlog.DefaultLockTimeout
	}
	return maxStatusPolls + scopeCleanupPolls + int(wait/startPollInterval)
}

// Keep the existing lock margin for synchronous hosts removal and file
// closes. The shim drains output and appends the exit before proxy shutdown.
func scopedPostKillPolls(job config.JobConfig) int {
	tail := shimDrainTimeout(job.Stop.GraceSeconds) + shimExitAppendTimeout + proxyStopTimeout
	return maxStatusPolls + scopeCleanupPolls + int((tail+startPollInterval-1)/startPollInterval)
}

// waitStopTarget retries the lock while a starting shim publishes its record.
func (s *Supervisor) waitStopTarget(ctx context.Context, job config.JobConfig) (*heldLock, jobSignalTarget, error) {
	last := errors.New("job lock is held without a record")
	refused := 0
	limit := maxStopTargetPolls
	for i := 0; i < limit; i++ {
		lock, err := holdLock(s.lockPath(job.Name))
		if err == nil {
			return lock, jobSignalTarget{}, nil
		}
		if !errors.Is(err, errLockBusy) {
			return nil, jobSignalTarget{}, err
		}
		target, err := s.signalTarget(job)
		if err != nil {
			last = err
			refused = 0
		} else if err = validateSignalTarget(target); err == nil {
			return stopTargetIfContextActive(ctx, target, last)
		} else if errors.Is(err, errSignalRefused) {
			last = err
			refused = stopTargetRefusals(target, refused)
			refusalLimit := stopRefusalLimit(target, job)
			limit = max(limit, refusalLimit)
			if refused >= refusalLimit {
				return nil, jobSignalTarget{}, last
			}
		} else {
			return nil, jobSignalTarget{}, fmt.Errorf("validate stop target: %w", err)
		}
		if !sleepContext(ctx, startPollInterval) {
			return nil, jobSignalTarget{}, errors.Join(last, ctx.Err())
		}
	}
	return nil, jobSignalTarget{}, last
}

func stopTargetIfContextActive(ctx context.Context, target jobSignalTarget, last error) (*heldLock, jobSignalTarget, error) {
	if ctx.Err() != nil {
		return nil, jobSignalTarget{}, errors.Join(last, ctx.Err())
	}
	return nil, target, nil
}

// Even a live shim can have a dead target while it clears the scope.
func stopRefusalLimit(target jobSignalTarget, job config.JobConfig) int {
	if target.Scope != "" {
		return scopedPostKillPolls(job)
	}
	return maxStatusPolls
}

func stopTargetRefusals(target jobSignalTarget, refused int) int {
	if recordShimStale(target) {
		return 0
	}
	return refused + 1
}

func (s *Supervisor) isRunning(job config.JobConfig) (bool, error) {
	return lockHeld(s.lockPath(job.Name))
}

// A successful check must release the lock before the shim can take it.
func lockBusy(lock *heldLock, err error) (bool, error) {
	if errors.Is(err, errLockBusy) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, lock.Close()
}

var stopPollPause = sleepContext

func (s *Supervisor) waitStopped(ctx context.Context, job config.JobConfig, target jobSignalTarget) bool {
	grace := max(job.Stop.GraceSeconds, 0)
	return s.waitForTarget(ctx, job, target, grace*100+1)
}

func (s *Supervisor) waitUnlocked(ctx context.Context, job config.JobConfig, target jobSignalTarget) bool {
	limit := barePostKillPolls
	if target.Scope != "" {
		limit = scopedPostKillPolls(job)
	}
	return s.waitForTarget(ctx, job, target, limit)
}

// A successor can hold the same lock. Only a readable replacement record
// ends the wait early. With zero grace, check once without sleeping.
func (s *Supervisor) waitForTarget(ctx context.Context, job config.JobConfig, target jobSignalTarget, limit int) bool {
	for i := 0; i <= limit; i++ {
		running, err := s.isRunning(job)
		if (err == nil && !running) || target.replaced() {
			return true
		}
		if limit == 1 || i == limit {
			break
		}
		if !stopPollPause(ctx, startPollInterval) || ctx.Err() != nil {
			return false
		}
	}
	return false
}
