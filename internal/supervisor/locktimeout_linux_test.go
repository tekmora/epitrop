//go:build linux

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
)

func TestStatusNeverStartedLeavesLockAbsent(t *testing.T) {
	sup := testSupervisor(t, testJob("idle", []string{"/bin/true"}))
	if st := statusOne(t, sup, "idle"); st.State != StateDead {
		t.Errorf("never started: %+v, want dead", st)
	}
	path := sup.lockPath("idle")
	assertPathMissing(t, filepath.Dir(path))
	assertPathMissing(t, path)
}

func TestLockHeldLeavesMissingPathsAbsent(t *testing.T) {
	for _, name := range []string{"file", "parent"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if name == "parent" {
				dir = filepath.Join(dir, "missing")
			}
			path := filepath.Join(dir, "job.lock")
			if held, err := lockHeld(path); err != nil || held {
				t.Fatalf("lockHeld(%s) = %v, %v, want false nil", path, held, err)
			}
			if name == "parent" {
				assertPathMissing(t, dir)
			}
			assertPathMissing(t, path)
		})
	}
}

// The supervisor reads and writes the event log under the configured lock timeout. Zero is
// passed on as zero, which the log reads as its own default.
func TestEventLogLimitsCarryTheConfiguredLockTimeout(t *testing.T) {
	cases := []struct {
		seconds int
		want    time.Duration
	}{
		{0, 0},
		{1, time.Second},
		{5, 5 * time.Second},
		{300, 300 * time.Second},
	}
	sup := testSupervisor(t, testJob("limits", []string{"/bin/true"}))
	for i := 0; i < len(cases); i++ {
		sup.cfg.EventLog.LockTimeoutSeconds = cases[i].seconds
		got := sup.eventLogLimits()
		if got.LockTimeout != cases[i].want {
			t.Errorf("lock_timeout_seconds %d: limits.LockTimeout = %s, want %s", cases[i].seconds, got.LockTimeout, cases[i].want)
		}
		if got.Clock == nil || got.MaxReplayRecords != sup.cfg.EventLog.MaxReplayRecords {
			t.Errorf("lock_timeout_seconds %d: limits = %+v, want the supervisor's clock and replay bound", cases[i].seconds, got)
		}
	}
}

// The shim appends the job's events, so it gets the same timeout: the supervisor passes it
// on the command line and the shim opens its log with it.
func TestShimIsStartedWithTheConfiguredLockTimeout(t *testing.T) {
	job := testJob("timeout-arg", []string{"/bin/true"})
	sup := testSupervisor(t, job)
	sup.cfg.EventLog.LockTimeoutSeconds = 42
	args := sup.shimCmd(testContext(t), job).Args
	if !hasArgPair(args, "--event-log-lock-timeout-seconds", "42") {
		t.Fatalf("shim args = %q, want --event-log-lock-timeout-seconds 42", args)
	}
	cfg, err := parseShimArgs(args[lastArgIndex(args, "__job-shim"):])
	if err != nil {
		t.Fatalf("parseShimArgs() = %v, want nil", err)
	}
	if cfg.EventLogLockTimeoutSeconds != 42 {
		t.Fatalf("shim config lock timeout = %d, want 42", cfg.EventLogLockTimeoutSeconds)
	}
	if got := shimEventLogLimits(cfg, clockwork.NewFakeClock()).LockTimeout; got != 42*time.Second {
		t.Fatalf("shim limits.LockTimeout = %s, want 42s", got)
	}
}

func TestShimCarriesConfiguredReplayLimit(t *testing.T) {
	if got := shimEventLogLimits(shimConfig{}, clockwork.NewFakeClock()).MaxReplayRecords; got != 0 {
		t.Fatalf("default shim replay limit = %d, want event log default", got)
	}
	job := testJob("replay-limit", []string{"/bin/true"})
	sup := testSupervisor(t, job)
	sup.cfg.EventLog.MaxReplayRecords = 200000
	args := sup.shimCmd(testContext(t), job).Args
	if !hasArgPair(args, "--event-log-max-replay-records", "200000") {
		t.Fatalf("shim args = %q, want configured replay limit", args)
	}
	cfg, err := parseShimArgs(args[lastArgIndex(args, "__job-shim"):])
	if err != nil {
		t.Fatalf("parseShimArgs() = %v", err)
	}
	if got := shimEventLogLimits(cfg, clockwork.NewFakeClock()).MaxReplayRecords; got != 200000 {
		t.Fatalf("shim replay limit = %d, want 200000", got)
	}
	appendShimTestEvent(t, cfg, "job.started", `{"state":"running","pid":10,"shim_pid":9,"since":"t1"}`)
	appendShimTestEvent(t, cfg, "job.exited", `{"state":"dead","code":0}`)
	cfg.UnlessStopped = true
	if err := checkShimNotStopped(cfg); err != nil {
		t.Fatalf("replay within configured limit = %v", err)
	}
	cfg.EventLogMaxReplayRecords = 1
	if err := checkShimNotStopped(cfg); err == nil {
		t.Fatal("replay beyond configured limit succeeded")
	}
}

// A shim started without the flag keeps the log's default; one started with a negative value
// is refused by the log, not run with a wait nobody chose.
func TestShimLockTimeoutDefaultAndRefusal(t *testing.T) {
	job := testJob("timeout-default", []string{"/bin/true"})
	sup := testSupervisor(t, job)
	full := sup.shimCmd(testContext(t), job).Args
	args := make([]string, 0, len(full))
	for i := lastArgIndex(full, "__job-shim"); i < len(full); i++ {
		if full[i] == "--event-log-lock-timeout-seconds" {
			i++
			continue
		}
		args = append(args, full[i])
	}
	cfg, err := parseShimArgs(args)
	if err != nil {
		t.Fatalf("parseShimArgs(no timeout flag) = %v, want nil", err)
	}
	if got := shimEventLogLimits(cfg, clockwork.NewFakeClock()).LockTimeout; got != 0 {
		t.Fatalf("shim limits.LockTimeout without the flag = %s, want 0 (the log's default)", got)
	}
	rt := testRuntime(t)
	_, err = shimWriter(shimConfig{EventLogDir: rt.EventLogDir, SigningKey: rt.KeyPath, EventLogLockTimeoutSeconds: -1})
	if err == nil || !strings.Contains(err.Error(), "lock timeout must be non-negative") {
		t.Fatalf("shimWriter(lock timeout -1) = %v, want the log's refusal of a negative lock timeout", err)
	}
}

func TestStartUnwritableLockDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("uid 0 can write to a read-only directory")
	}
	sup, _, starts := countingShimSupervisor(t, "idle")
	dir := filepath.Dir(sup.lockPath("idle"))
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(testContext(t), "idle"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("Start = %v, want permission error for %s", err, dir)
	}
	assertPathMissing(t, starts)
}

func TestStopLastPause(t *testing.T) {
	for _, change := range []string{"grace-replacement", "post-kill-replacement", "unlock", "cancel"} {
		t.Run(change, func(t *testing.T) { checkLastPause(t, change) })
	}
}

func checkLastPause(t *testing.T, change string) {
	t.Helper()
	job := testJob("daemon", []string{"/bin/true"})
	sup := testSupervisor(t, job)
	lock := holdRunningRecordForShim(t, sup, job.Name, os.Getpid(), "old")
	release := sync.OnceFunc(func() { closeTestHeldLock(t, lock) })
	t.Cleanup(release)
	target, err := sup.signalTarget(job)
	if err != nil {
		t.Fatal(err)
	}
	wait, last := sup.waitStopped, job.Stop.GraceSeconds*100+1
	if change == "post-kill-replacement" {
		wait, last = sup.waitUnlocked, barePostKillPolls
	}
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	pause := stopPollPause
	t.Cleanup(func() { stopPollPause = pause })
	pauses := 0
	stopPollPause = func(context.Context, time.Duration) bool {
		pauses++
		if pauses == last {
			switch change {
			case "cancel":
				cancel()
				release()
			case "unlock":
				release()
			default:
				replaceRunRecord(t, jobRecord{Name: job.Name, StartedAt: "new"})
			}
		}
		return true
	}
	if got := wait(ctx, job, target); got != (change != "cancel") || pauses != last {
		t.Fatalf("wait = %t after %d pauses, want %t after %d", got, pauses, change != "cancel", last)
	}
}

// Hold the same exclusive lock as a status check and release it at a
// chosen poll. Zero leaves it held until the test ends.
func holdStatusLock(t *testing.T, path string, releaseAt int) *int {
	t.Helper()
	lock, err := holdLock(path)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { closeTestHeldLock(t, lock) })
	t.Cleanup(release)
	oldJob, oldShim := jobLockPause, shimLockPause
	t.Cleanup(func() { jobLockPause, shimLockPause = oldJob, oldShim })
	polls := 0
	shimLockPause = func(d time.Duration) {
		if d != startPollInterval {
			t.Fatalf("lock pause = %s, want %s", d, startPollInterval)
		}
		polls++
		if polls == releaseAt {
			release()
		}
	}
	jobLockPause = func(ctx context.Context, d time.Duration) bool {
		shimLockPause(d)
		return ctx.Err() == nil
	}
	return &polls
}

func TestStartDuringStatusLock(t *testing.T) {
	for _, once := range []bool{false, true} {
		for _, release := range []int{2, 0} {
			t.Run(fmt.Sprintf("once=%t/release=%d", once, release), func(t *testing.T) {
				checkStartDuringStatus(t, once, release)
			})
		}
	}
}

func checkStartDuringStatus(t *testing.T, once bool, release int) {
	t.Helper()
	sup := testSupervisor(t, testJob("idle", []string{"/bin/true"}))
	polls := holdStatusLock(t, sup.lockPath("idle"), release)
	start := sup.Start
	if once {
		start = sup.StartOnce
	}
	wantPolls, wantStarts := release, 1
	var wantErr error
	if release == 0 {
		wantPolls, wantStarts = 25, 0
		if once {
			wantErr = ErrRunning
		}
	}
	err := start(testContext(t), "idle")
	starts := countEvents(t, sup.cfg.EventLog.Dir, "job.started")
	if !errors.Is(err, wantErr) || *polls != wantPolls || starts != wantStarts {
		t.Fatalf("start = %v, polls=%d, starts=%d, want %v, %d, %d", err, *polls, starts, wantErr, wantPolls, wantStarts)
	}
}

func TestManualShimDuringStatusLock(t *testing.T) {
	cfg := validShimConfig(t, "idle")
	polls := holdStatusLock(t, cfg.LockPath, 2)
	lock, err := holdShimLock(cfg)
	if lock != nil {
		defer closeTestHeldLock(t, lock)
	}
	if err != nil || lock == nil || *polls != 2 {
		t.Fatalf("shim lock = %v, %v after %d polls, want lock after 2", lock, err, *polls)
	}
}

func TestOverlappingStatusLocks(t *testing.T) {
	sup := testSupervisor(t, testJob("ended", []string{"/bin/true"}))
	plantScopeRecord(t, shimConfig{RecordPath: sup.recordPath("ended")}, `{"name":"ended","scope":""}`)
	polls := holdStatusLock(t, sup.lockPath("ended"), 2)
	if got := statusOne(t, sup, "ended"); got.State != StateDead || *polls != 2 {
		t.Fatalf("status = %s after %d polls, want dead after 2", got.State, *polls)
	}
}

func TestJobLockWaitCanceled(t *testing.T) {
	for _, op := range []string{"start", "once", "status"} {
		t.Run(op, func(t *testing.T) {
			sup := testSupervisor(t, testJob("idle", []string{"/bin/true"}))
			holdStatusLock(t, sup.lockPath("idle"), 0)
			ctx, cancel := context.WithCancel(testContext(t))
			defer cancel()
			jobLockPause = func(context.Context, time.Duration) bool {
				cancel()
				return true
			}
			var err error
			switch op {
			case "start":
				err = sup.Start(ctx, "idle")
			case "once":
				err = sup.StartOnce(ctx, "idle")
			case "status":
				_, err = sup.Status(ctx, "idle")
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s = %v, want cancellation", op, err)
			}
		})
	}
}

// A recheck cut short by a cancel decides nothing: no lost run, no trigger and no
// finding may follow from it.
func TestReconcileLockWaitCanceled(t *testing.T) {
	marked := eventlog.Job{State: string(StateRunning), LastEvent: "job.started", SupervisorStopped: true}
	paths := map[string]func(*Supervisor, context.Context, config.JobConfig) error{
		"marked": func(s *Supervisor, ctx context.Context, job config.JobConfig) error {
			_, err := s.reconcileMarkedJob(ctx, job, marked)
			return err
		},
		"always": func(s *Supervisor, ctx context.Context, job config.JobConfig) error {
			return s.reconcileAlwaysJob(ctx, job, marked)
		},
		"cron": func(s *Supervisor, ctx context.Context, job config.JobConfig) error {
			return s.triggerCronJob(ctx, job, marked, s.clk.Now())
		},
		"event": func(s *Supervisor, ctx context.Context, job config.JobConfig) error {
			return s.reconcileEventJob(ctx, job, marked, []uint64{1})
		},
		"finding": func(s *Supervisor, ctx context.Context, job config.JobConfig) error {
			stopped := eventlog.State{Jobs: map[string]eventlog.Job{job.Name: {State: string(StateStopped)}}}
			_, err := s.downJobsIfNoneAlive(ctx, stopped, s.clk.Now())
			return err
		},
	}
	for name, run := range paths {
		t.Run(name, func(t *testing.T) {
			job := testJob("busy", []string{"/bin/true"})
			sup := testSupervisor(t, job)
			holdStatusLock(t, sup.lockPath(job.Name), 0)
			ctx, cancel := context.WithCancel(testContext(t))
			defer cancel()
			polls := 0
			jobLockPause = func(context.Context, time.Duration) bool {
				polls++
				cancel()
				return false
			}
			if err := run(sup, ctx, job); err != context.Canceled || polls != 1 { //nolint:errorlint // a later step would wrap the error
				t.Fatalf("%s = %v after %d polls, want the bare cancellation after 1", name, err, polls)
			}
		})
	}
}
