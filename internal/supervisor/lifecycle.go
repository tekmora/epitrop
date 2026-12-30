// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
)

func (s *Supervisor) Stop(ctx context.Context, name string) error {
	if err := readyContext(ctx, "stop"); err != nil {
		return err
	}
	if name == "" {
		for i := 0; i < len(s.cfg.Jobs); i++ {
			if err := s.stopOne(ctx, s.cfg.Jobs[i].Name); err != nil {
				return err
			}
		}
		return nil
	}
	return s.stopOne(ctx, name)
}

var waitStopTargetForStop = (*Supervisor).waitStopTarget
var terminateStopTarget = (*Supervisor).terminateTarget

// stopCommitTimeout budgets each attempt's grace and bounded target/lock polls,
// plus the final scope check and stop-marker append.
func stopCommitTimeout(job config.JobConfig) time.Duration {
	grace := max(job.Stop.GraceSeconds, 0)
	polls := scopedPostKillPolls(job)
	attempt := time.Duration(grace)*time.Second + time.Duration(polls+max(maxStopTargetPolls, polls)+1)*startPollInterval
	return maxStopAttempts*attempt + scopeCleanupTimeout + scopeCommandWaitDelay + supervisorStopMarkTimeout
}

func (s *Supervisor) stopOne(ctx context.Context, name string) error {
	job, err := s.job(name)
	if err != nil {
		return err
	}
	lock, target, err := waitStopTargetForStop(s, ctx, job)
	if err != nil {
		return fmt.Errorf("supervisor: stop %s: %w", name, err)
	}
	if err = ctx.Err(); err != nil {
		if lock != nil {
			err = errors.Join(err, lock.Close())
		}
		return fmt.Errorf("supervisor: stop %s: %w", name, err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopCommitTimeout(job))
	defer cancel()
	if lock != nil {
		return s.recordStopped(ctx, name, lock)
	}
	return s.stopCommitted(ctx, job, target)
}

func (s *Supervisor) stopCommitted(ctx context.Context, job config.JobConfig, target jobSignalTarget) error {
	name := job.Name
	for attempt := 0; attempt < maxStopAttempts; attempt++ {
		if err := terminateStopTarget(s, ctx, job, target); err != nil {
			return err
		}
		if attempt+1 == maxStopAttempts {
			break
		}
		lock, next, err := waitStopTargetForStop(s, ctx, job)
		if err != nil {
			return fmt.Errorf("supervisor: stop %s: %w", name, err)
		}
		if lock != nil {
			return s.recordStopped(ctx, name, lock)
		}
		target = next
	}
	lock, err := holdLock(s.lockPath(name))
	if errors.Is(err, errLockBusy) {
		return fmt.Errorf("supervisor: stop %s: lock remained busy after %d attempts", name, maxStopAttempts)
	}
	if err != nil {
		return fmt.Errorf("supervisor: stop %s: %w", name, err)
	}
	return s.recordStopped(ctx, name, lock)
}

// The shim can release the lock after a failed cleanup. Recheck the
// recorded scope before committing the stop, while a restart is excluded.
func (s *Supervisor) recordStopped(ctx context.Context, name string, lock *heldLock) error {
	err := clearStoppedScope(ctx, s.recordPath(name))
	if err == nil {
		err = s.appendJobEvent(ctx, "job.stopped", name, map[string]any{"state": string(StateStopped)})
	}
	return errors.Join(err, lock.Close())
}

// terminate ends a running job: its stop signal to the process group, its grace period,
// then a kill of the group. It records nothing; the shim records the exit.
func (s *Supervisor) terminate(ctx context.Context, job config.JobConfig) error {
	target, err := s.signalTarget(job)
	if err != nil {
		return err
	}
	return s.terminateTarget(ctx, job, target)
}

func (s *Supervisor) terminateTarget(ctx context.Context, job config.JobConfig, target jobSignalTarget) error {
	if err := signalProcessGroup(target, job.Stop.Signal); err != nil {
		return s.refusalStands(job, err)
	}
	if !s.waitStopped(ctx, job) {
		if s.stopTargetReplaced(job, target) {
			return nil
		}
		if err := killProcess(target); err != nil {
			return s.refusalStands(job, err)
		}
		if !s.waitUnlocked(ctx, job, target.Scope != "") {
			if ctx.Err() == nil && s.stopTargetReplaced(job, target) {
				return nil
			}
			return fmt.Errorf("supervisor: stop %s: lock stayed held after SIGKILL", job.Name)
		}
	}
	return nil
}

func (s *Supervisor) stopTargetReplaced(job config.JobConfig, target jobSignalTarget) bool {
	current, err := s.signalTarget(job)
	if err != nil || (current.PID == target.PID && current.ShimPID == target.ShimPID) {
		return false
	}
	return validateSignalTarget(current) == nil
}

// refusalStands is the result of a signal that was refused. A shim that exits releases the
// job's lock before the kernel gives its job another parent, so a stop in that moment finds
// the job and its shim alive and the lock free, and refuses. The job is then no longer
// running as Status counts it, and the shim's exit kills it (Pdeathsig): the job has ended,
// nothing is signalled, and the result is nil. While the lock is held, or cannot be read,
// the refusal stands.
func (s *Supervisor) refusalStands(job config.JobConfig, refusal error) error {
	running, err := s.isRunning(job)
	if err != nil || running {
		return refusal
	}
	return nil
}

// endIfStale ends a running job whose heartbeat is stale, after recording job.stale, and
// reports whether it did. No job.stopped is recorded: the shim records the exit, and the
// job's restart policy decides on the next reconcile.
func (s *Supervisor) endIfStale(ctx context.Context, job config.JobConfig, st eventlog.Job) (bool, error) {
	status := s.statusFor(job, st)
	if status.State != StateRunning || !status.Stale {
		return false, nil
	}
	payload := map[string]any{"pid": status.PID, "shim_pid": status.ShimPID, "last_beat": status.LastBeat, "max_age_seconds": job.Heartbeat.MaxAgeSeconds}
	if err := s.appendJobEvent(ctx, "job.stale", job.Name, payload); err != nil {
		return false, err
	}
	return true, s.terminate(ctx, job)
}

var errSignalRefused = errors.New("signal target refused")

func (s *Supervisor) signalTarget(job config.JobConfig) (jobSignalTarget, error) {
	recordPath := s.recordPath(job.Name)
	rec, ok := readJobRecord(recordPath)
	if !ok {
		return jobSignalTarget{}, fmt.Errorf("supervisor: record %s: missing or invalid", recordPath)
	}
	return jobSignalTarget{
		Name:       job.Name,
		PID:        rec.PID,
		ShimPID:    rec.ShimPID,
		RecordPath: recordPath,
		LockPath:   s.lockPath(job.Name),
		Scope:      rec.Scope,
	}, nil
}

// Supervise reconciles every poll interval until ctx ends, and on every return marks the
// jobs it leaves recorded running (see markSupervisorStopped). A marker that cannot be
// written is returned joined with the reason Supervise ended for.
func (s *Supervisor) Supervise(ctx context.Context) error {
	if err := readyContext(ctx, "supervise"); err != nil {
		return err
	}
	writer, err := eventlog.Open(s.cfg.EventLog.Dir, s.signer, s.eventLogLimits())
	if err != nil {
		return fmt.Errorf("supervisor: open event log %s: %w", s.cfg.EventLog.Dir, err)
	}
	if _, err = writer.RepairTail(ctx); err != nil {
		return fmt.Errorf("supervisor: repair event log tail %s: %w", s.cfg.EventLog.Dir, err)
	}
	err = s.superviseLoop(ctx)
	if markErr := s.markSupervisorStopped(); markErr != nil {
		return errors.Join(err, markErr)
	}
	return err
}

func (s *Supervisor) superviseLoop(ctx context.Context) error {
	var episode findingEpisode
	for tick := 0; tick < maxSuperviseTicks; tick++ {
		state, err := s.reconcile(ctx)
		if err != nil {
			return err
		}
		candidates := s.lostOnceCandidates(ctx, state)
		err = s.checkNoJobAlive(ctx, state, &episode)
		if s.afterTick != nil {
			s.afterTick()
		}
		if err != nil {
			return err
		}
		if !sleepContext(ctx, s.pollInterval) || ctx.Err() != nil {
			return ctx.Err()
		}
		s.rememberLostOnce(candidates)
	}
	return fmt.Errorf("supervisor: supervise exceeded %d ticks", maxSuperviseTicks)
}

// markSupervisorStopped appends job.supervisor_stopped for each configured job whose run this
// supervisor observed (on Reconcile or Start) and that the event log still records running
// with that start time, unless this supervisor started and collected that run's shim with an
// exit other than SIGTERM, or this supervisor established a once run with that start time lost
// before the stop (named in a no-job-alive finding, or read lock-free before a full poll sleep
// that the stop did not cut short). It does not read the job's lock: a stop of the supervisor's
// unit sends SIGTERM to the shims in the same cgroup at the same time, so each shim exits and
// frees its lock before the marker is written. A job whose exit the shim recorded before the
// marker is no longer recorded running and gets none, and a shim this supervisor started that
// died on its own (exit code, SIGKILL or crash) is collected with a non-SIGTERM status and gets
// none; only a run this supervisor adopted rather than started (no wait status) whose shim died
// unrecorded shortly before the stop reads as interrupted rather than lost, a window of one poll
// interval, or two for a once run, whose lock-free read counts only after a full poll sleep.
// Whatever ended Supervise, its context has ended too, so each job's checked append runs under
// a supervisorStopMarkTimeout deadline of its own: a slow or failing append for one job does not
// shorten the next. Because the event log appends one record at a time, a supervisor killed in
// the middle of marking still leaves the remaining jobs without a marker, and the next
// supervisor records them lost like a crash. The unit that runs the supervisor ends its jobs
// with it, and nothing else records their exit: the next supervisor reads the marker to tell
// this stop from a loss (reconcileJob).
func (s *Supervisor) markSupervisorStopped() error {
	pid := os.Getpid()
	var errs []error
	for i := 0; i < len(s.cfg.Jobs); i++ {
		if err := s.markOneJobStopped(s.cfg.Jobs[i], pid); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrStopMarkersNotWritten, errors.Join(errs...))
	}
	return nil
}

func (s *Supervisor) observeRunning(name string, since string) {
	if since == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.observedSince == nil {
		s.observedSince = make(map[string]string, len(s.cfg.Jobs))
	}
	if s.lostOnceSince[name] != since {
		delete(s.lostOnceSince, name)
	}
	s.observedSince[name] = since
}

func (s *Supervisor) observeReconciled(state eventlog.State) {
	for i := 0; i < len(s.cfg.Jobs); i++ {
		name := s.cfg.Jobs[i].Name
		if job := state.Jobs[name]; job.State == string(StateRunning) {
			s.observeRunning(name, job.Since)
		}
	}
}

// markOneJobStopped appends job.supervisor_stopped for job when the replay under the
// event-log lock still records the run this supervisor observed running, this supervisor did
// not establish that run lost before the stop (canMarkJobStopped), and any exit status
// collected from that run's shim was SIGTERM. The job's lock is not read because the stop's
// SIGTERM reaches the shims at the same time; only an adopted run (no wait status) whose shim
// died unrecorded shortly before the stop reads as interrupted rather than lost (a window of
// one poll interval, two for a once run).
func (s *Supervisor) markOneJobStopped(job config.JobConfig, pid int) error {
	ctx, cancel := context.WithTimeout(context.Background(), stopMarkTimeout)
	defer cancel()
	_, err := s.appendCheckedJobEvent(ctx, eventSupervisorStopped, job.Name, func(st eventlog.Job) map[string]any {
		return map[string]any{"supervisor_pid": pid, "since": st.Since}
	}, func(cctx context.Context, st eventlog.Job) (bool, error) {
		if err := s.waitPendingShimCollector(cctx, job.Name, st); err != nil {
			return false, err
		}
		stopCollectorCheck("checked")
		if s.canMarkJobStopped(job.Name, st) {
			return true, nil
		}
		if err := s.waitPendingShimCollector(cctx, job.Name, st); err != nil {
			return false, err
		}
		return s.canMarkJobStopped(job.Name, st), nil
	})
	return err
}

func (s *Supervisor) waitPendingShimCollector(ctx context.Context, name string, st eventlog.Job) error {
	if st.State != string(StateRunning) || st.Since == "" {
		return nil
	}
	s.mu.Lock()
	since := s.observedSince[name]
	spawned, hasSpawned := s.spawnedShim[name]
	if old, ok := s.priorShims[name][st.ShimPID]; ok && spawned.pid != st.ShimPID {
		spawned, hasSpawned = old.spawned, true
	}
	s.mu.Unlock()
	if !pendingCollectorMatches(st, since, spawned, hasSpawned) {
		return nil
	}
	stopCollectorCheck("waiting")
	select {
	case <-spawned.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait shim collector: %w", ctx.Err())
	}
}

func pendingCollectorMatches(st eventlog.Job, since string, spawned spawnedShim, found bool) bool {
	return found && spawned.done != nil && st.Since == since && st.ShimPID == spawned.pid && shimExited(spawned.pid)
}

func (s *Supervisor) canMarkJobStopped(name string, st eventlog.Job) bool {
	if st.State != string(StateRunning) || st.Since == "" {
		return false
	}
	s.mu.Lock()
	since := s.observedSince[name]
	spawned := s.spawnedShim[name]
	lostSince := s.lostOnceSince[name]
	end, hasEnd := s.collectedShim[name]
	if old, ok := s.priorShims[name][st.ShimPID]; ok && spawned.pid != st.ShimPID {
		spawned, end, hasEnd = old.spawned, old.end, old.hasEnd
	}
	s.mu.Unlock()
	if st.Since != since || st.Since == lostSince {
		return false
	}
	return shimAllowsStopMarker(st.ShimPID, spawned, end, hasEnd)
}

func shimAllowsStopMarker(shimPID int, spawned spawnedShim, end collectedShim, hasEnd bool) bool {
	if hasEnd && end.pid == shimPID {
		return end.sigterm
	}
	return spawned.pid != shimPID || !shimExited(spawned.pid)
}

func (s *Supervisor) Reconcile(ctx context.Context) error {
	_, err := s.reconcile(ctx)
	return err
}

// reconcile is Reconcile that also returns the state it replayed, the state the tick acted
// on; Supervise decides from it whether any job is alive.
func (s *Supervisor) reconcile(ctx context.Context) (eventlog.State, error) {
	if err := readyContext(ctx, "reconcile"); err != nil {
		return eventlog.State{}, err
	}
	collector := &eventMatchCollector{jobs: s.cfg.Jobs, matches: map[string][]uint64{}}
	state, err := s.replayStateWithReducer(ctx, collector.reduce)
	if err != nil {
		return eventlog.State{}, err
	}
	s.observeReconciled(state)
	for i := 0; i < len(s.cfg.Jobs); i++ {
		job := s.cfg.Jobs[i]
		ended, err := s.endIfStale(ctx, job, state.Jobs[job.Name])
		if err != nil {
			return eventlog.State{}, err
		}
		if ended {
			continue
		}
		if err = s.reconcileJob(ctx, job, state.Jobs[job.Name], collector.matches[job.Name], collector.head); err != nil {
			return eventlog.State{}, err
		}
	}
	return state, nil
}

// waitStarted waits until the event log records a start by the shim just spawned. It
// does not require the job to still be running: a job that started and already exited
// did start, and polling for "running" would miss it between two polls. A shim that has
// exited records nothing more, so the wait ends one replay after it is seen gone.
func (s *Supervisor) waitStarted(ctx context.Context, name string, before eventlog.Job, shimPID int, automatic bool) error {
	return s.waitStartedFor(ctx, name, before, shimPID, automatic, nil)
}

func startWaitPolls(automatic bool) int {
	polls := maxStartPolls + scopeCleanupPolls + int((guardStartTimeout+startPollInterval-1)/startPollInterval)
	if automatic {
		polls += shimLockPolls + int((shimReplayTimeout+startPollInterval-1)/startPollInterval)
	}
	return polls
}

// Tests shorten the start wait through this limit.
var startWaitPollLimit = startWaitPolls

func (s *Supervisor) waitStartedFor(ctx context.Context, name string, before eventlog.Job, shimPID int, automatic bool, result *shimStartResult) error {
	var lastErr error
	shimGone := false
	for i := 0; i < startWaitPollLimit(automatic); i++ {
		state, err := s.replayState(ctx)
		if err == nil {
			if settled, startErr := s.settleStart(name, state.Jobs[name], before, shimPID, shimGone); settled {
				return startErr
			}
		}
		if ctx.Err() != nil {
			return startWaitEnded(name, ctx.Err(), errors.Join(lastErr, s.observeStartedOnCancel(name, before, shimPID)))
		}
		lastErr = lastReplayError(lastErr, err, ctx.Err())
		if shimGone {
			break
		}
		shimGone = shimExited(shimPID)
		if !shimGone && !sleepContext(ctx, startPollInterval) {
			return startWaitEnded(name, ctx.Err(), errors.Join(lastErr, s.observeStartedOnCancel(name, before, shimPID)))
		}
	}
	if lastErr != nil {
		return fmt.Errorf("supervisor: %s did not start: %w", name, lastErr)
	}
	return s.startNotRecorded(ctx, name, shimGone, automatic, result)
}

func (s *Supervisor) startNotRecorded(ctx context.Context, name string, gone, automatic bool, result *shimStartResult) error {
	if !gone {
		return fmt.Errorf("supervisor: %s did not start", name)
	}
	if automatic && shimStoppedBeforeStart(ctx, result) {
		return fmt.Errorf("%w: %s", ErrStoppedBeforeStart, name)
	}
	return fmt.Errorf("supervisor: %s did not start: its shim exited without recording a start; a refused job's log names the reason", name)
}

func shimStoppedBeforeStart(ctx context.Context, result *shimStartResult) bool {
	if result == nil {
		return false
	}
	select {
	case <-result.done:
		return result.stopped
	case <-ctx.Done():
		return false
	}
}

// lastReplayError keeps the result of the last replay that ran to its end. A replay the
// caller's context cut short says nothing about the log, so it leaves the previous result.
func lastReplayError(previous error, replayErr error, ctxErr error) error {
	if ctxErr != nil {
		return previous
	}
	return replayErr
}

// startWaitEnded is the error of a wait the caller's context ended. A replay that was still
// failing then is part of the answer: without it the caller sees only a deadline.
func startWaitEnded(name string, ctxErr error, lastErr error) error {
	if lastErr == nil {
		return fmt.Errorf("supervisor: %s did not start: %w", name, ctxErr)
	}
	return fmt.Errorf("supervisor: %s did not start: %w; last replay: %w", name, ctxErr, lastErr)
}

// shimExited reports whether the shim has exited. A shim whose state cannot be read is
// taken as alive; the caller's poll bound still holds.
func shimExited(pid int) bool {
	gone, err := processGone(pid)
	return err == nil && gone
}

func (s *Supervisor) settleStart(name string, job eventlog.Job, before eventlog.Job, shimPID int, shimGone bool) (bool, error) {
	settled, err := startOutcome(name, job, before, shimPID)
	if settled && errors.Is(err, ErrStoppedBeforeStart) && !shimGone {
		return false, nil
	}
	if settled && err == nil {
		s.observeRunning(name, job.Since)
	}
	return settled, err
}

// observeStartedOnCancel replays once more when a stop ends the start wait, so a start the
// shim recorded just before the stop is observed and can still get its stop marker.
func (s *Supervisor) observeStartedOnCancel(name string, before eventlog.Job, shimPID int) error {
	ctx, cancel := context.WithTimeout(context.Background(), stopMarkTimeout)
	defer cancel()
	state, err := s.replayState(ctx)
	if err != nil {
		return err
	}
	job := state.Jobs[name]
	if settled, startErr := startOutcome(name, job, before, shimPID); settled && startErr == nil {
		s.observeRunning(name, job.Since)
	}
	return nil
}

// startOutcome reports whether the shim has settled this start, by recording it, refusing
// it, or leaving a job record that turned stopped after before.
func startOutcome(name string, job eventlog.Job, before eventlog.Job, shimPID int) (bool, error) {
	if startedBy(job, before, shimPID) {
		return true, nil
	}
	if refusedBy(job, before, shimPID) {
		return true, fmt.Errorf("%w: %s: %s", ErrRefused, name, job.LastReason)
	}
	if stoppedAfter(job, before) {
		return true, fmt.Errorf("%w: %s", ErrStoppedBeforeStart, name)
	}
	return false, nil
}

func stoppedAfter(job eventlog.Job, before eventlog.Job) bool {
	return job.State == string(StateStopped) && before.State != string(StateStopped)
}

// refusedBy reports whether job's last event is a refusal by shimPID recorded after before
// was read. As with a start, the changed time is what proves the refusal is new.
func refusedBy(job eventlog.Job, before eventlog.Job, shimPID int) bool {
	if job.LastEvent != "job.refused" || job.RefusedShimPID != shimPID || job.RefusedAt == "" {
		return false
	}
	return job.RefusedAt != before.RefusedAt
}

// startedBy reports whether job holds a start by shimPID recorded after before was read.
// Only job.started and job.adopted set ShimPID and Since (both from the shim's own record),
// and later events keep both, so a start followed by an exit still counts. A changed start
// time is what proves the start is new; a reused shim PID cannot pass on an old record.
func startedBy(job eventlog.Job, before eventlog.Job, shimPID int) bool {
	if job.ShimPID != shimPID || job.Since == "" {
		return false
	}
	return job.Since != before.Since
}
