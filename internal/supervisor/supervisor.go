package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/golusoris/golusoris/core/clock"
	corereceipt "github.com/golusoris/golusoris/core/crypto/receipt"
	"github.com/jonboulle/clockwork"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
	"github.com/tekmora/epitrop/internal/telemetry"
)

const (
	StateRunning JobRunState = "running"
	StateDead    JobRunState = "dead"
	StateStopped JobRunState = "stopped"

	defaultPollInterval = time.Second
	defaultWriteTimeout = 5 * time.Second
	maxJobRuntime       = 365 * 24 * time.Hour
	maxStatusPolls      = 100
	maxStopAttempts     = 3
	// Allow 15 s for shim startup and scope confirmation. startWaitPolls
	// adds cleanup, acknowledgment and any automatic restart waits.
	maxStartPolls     = 1500
	startPollInterval = 10 * time.Millisecond
	// Shims this supervisor started and has not collected yet. A job's lock allows one live
	// shim per job, so twice the number of jobs a config may hold is never reached in order.
	maxShimWaiters      = 2 * config.MaxJobs
	maxPriorShimRecords = 2 * maxShimWaiters
	maxSuperviseTicks   = 1 << 30
	// supervisorStopMarkTimeout bounds each stop-marker append.
	supervisorStopMarkTimeout = 5 * time.Second
)

// stopMarkTimeout is how long each job's stop-marker append may wait. It is a package
// variable so tests can shrink the bound without sleeping for seconds.
var stopMarkTimeout = supervisorStopMarkTimeout

var (
	ErrUnknownJob = errors.New("supervisor: unknown job")
	// ErrRefused marks a start the shim refused; the error text carries the job and the reason.
	ErrRefused      = errors.New("supervisor: job refused")
	ErrNotSupported = errors.New("supervisor: not-supported")
	// ErrBusy means the start found the job lock held without a confirmed live shim: another start or stop
	// holds it, or the record of a running shim cannot be read.
	ErrBusy = errors.New("supervisor: job lock was held but no live shim is confirmed")
	// ErrRunning means StartOnce found a live shim for this job.
	ErrRunning = errors.New("supervisor: job is running")
	// ErrStoppedBeforeStart means the job was stopped or started anew before the shim started it.
	// Reconcile treats it as no error for automatic and triggered starts.
	ErrStoppedBeforeStart = errors.New("supervisor: job stopped before start")
	// ErrStopMarkersNotWritten marks a Supervise return whose stop markers could not all be
	// written to the event log.
	ErrStopMarkersNotWritten = errors.New("supervisor: stop markers not written")
)

type JobRunState string

// RecordedJob is a job as the event log tells it.
type RecordedJob = eventlog.Job

type JobStatus struct {
	Name     string
	State    JobRunState
	PID      int
	ShimPID  int
	Since    string
	Restarts int
	Sandbox  string
	// Stale is set for a running job whose last beat, LastBeat, is older than its heartbeat
	// allows. LastBeat is empty for a job without a heartbeat.
	Stale    bool
	LastBeat string
}

type jobSignalTarget struct {
	Name           string
	PID            int
	ShimPID        int
	ShimStartTicks string
	Since          string
	RecordPath     string
	LockPath       string
	Scope          string
}

type Options struct {
	Clock        clock.Clock
	ShimCommand  []string
	PollInterval time.Duration
	// Stderr receives what the supervisor reports to its operator: the no-job-alive finding
	// and a shim that could not be collected. Nil means os.Stderr.
	Stderr io.Writer
}

type spawnedShim struct {
	pid  int
	done chan struct{}
}

type shimStartResult struct {
	done    chan struct{}
	stopped bool
	busy    bool
}

type collectedShim struct {
	pid     int
	sigterm bool
	stopped bool
}

type priorShim struct {
	spawned spawnedShim
	end     collectedShim
	hasEnd  bool
}

type Supervisor struct {
	cfg           config.Config
	signer        *corereceipt.Signer
	clk           clock.Clock
	shimCommand   []string
	pollInterval  time.Duration
	shimWaiters   atomic.Int32
	mu            sync.Mutex
	observedSince map[string]string
	lostOnceSince map[string]string
	spawnedShim   map[string]spawnedShim
	collectedShim map[string]collectedShim
	priorShims    map[string]map[int]priorShim
	stderr        io.Writer
	stderrOnce    sync.Once
	stderrSink    *lineSink
	writeTimeout  time.Duration
	// afterTick and beforeConfirmReplay are test hooks; nil in production.
	afterTick           func()
	beforeConfirmReplay func()
}

// beforeRecordCollectedShim is a test seam called in collectShim after cmd.Wait returns and
// before the collected status is recorded.
var beforeRecordCollectedShim = func(string, int) {}

// stopCollectorCheck is a test seam in the stop marker's collector check: "checked" after
// the first check, "waiting" before it waits on a pending collector.
var stopCollectorCheck = func(string) {}

// automaticShimStart is a test seam around an automatic restart's shim start: "before"
// ahead of cmd.Start, "spawned" once the shim runs and before it is recorded.
var automaticShimStart = func(string) {}

// reportShimError tells the operator about a shim that could not be collected. Nothing
// returns to a caller from the waiter, so it goes to the supervisor's stderr like the
// shim's own errors.
var reportShimError = func(w *lineSink, timeout time.Duration, name string, err error) {
	if _, werr := writeLine(context.Background(), w, fmt.Sprintf("Error: collect shim of %s: %v", foldWhitespace(name), err), timeout); werr != nil {
		if w == defaultStderrSink {
			return
		}
		if _, fallbackErr := writeLine(context.Background(), defaultStderrSink, fmt.Sprintf("Error: collect shim of %s: %v (stderr write: %v)", foldWhitespace(name), err, werr), timeout); fallbackErr != nil {
			return
		}
	}
}

func New(cfg config.Config, opts Options) (*Supervisor, error) {
	if err := platformSupported(); err != nil {
		return nil, err
	}
	if opts.Clock == nil {
		opts.Clock = clockwork.NewRealClock()
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = defaultPollInterval
	}
	if len(opts.ShimCommand) == 0 {
		path, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("supervisor: executable: %w", err)
		}
		opts.ShimCommand = []string{path}
	}
	if err := checkConfig(cfg); err != nil {
		return nil, err
	}
	cfg = normalizeConfig(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	signer, err := eventlog.NewSignerFromKeyFile(ctx, cfg.EventLog.SigningKeyPath, cfg.EventLog.Dir, opts.Clock)
	if err != nil {
		return nil, err
	}
	return &Supervisor{cfg: cfg, signer: signer, clk: opts.Clock, shimCommand: opts.ShimCommand, pollInterval: opts.PollInterval, stderr: opts.Stderr, writeTimeout: defaultWriteTimeout}, nil
}

func (s *Supervisor) PublicKey() string {
	return s.signer.PublicKey()
}

// Start leaves a job with a confirmed live shim alone. A held lock without
// such a shim returns an error wrapping ErrBusy. An empty name starts jobs
// in configuration order up to the first error.
func (s *Supervisor) Start(ctx context.Context, name string) error {
	if err := readyContext(ctx, "start"); err != nil {
		return err
	}
	if name == "" {
		for i := 0; i < len(s.cfg.Jobs); i++ {
			if err := s.startJob(ctx, s.cfg.Jobs[i].Name, eventlog.Job{}, startManual); err != nil {
				return err
			}
		}
		return nil
	}
	return s.startJob(ctx, name, eventlog.Job{}, startManual)
}

// StartOnce starts one named job. A confirmed live shim returns an error
// wrapping ErrRunning. Like Start, it returns ErrBusy wrapped with the job
// name if the lock is held and the shim cannot be confirmed.
//
// Both methods accept a start recorded by their shim even if a stop follows.
// A change to stopped without a recorded start yields ErrStoppedBeforeStart.
func (s *Supervisor) StartOnce(ctx context.Context, name string) error {
	if err := readyContext(ctx, "start"); err != nil {
		return err
	}
	return s.startJob(ctx, name, eventlog.Job{}, startOnce)
}

// Recorded returns the named job as the event log tells it: its last start, and the exit or
// the refusal that followed. Status says whether a job runs now; this says how it ended.
func (s *Supervisor) Recorded(ctx context.Context, name string) (RecordedJob, error) {
	if err := readyContext(ctx, "recorded"); err != nil {
		return eventlog.Job{}, err
	}
	job, err := s.job(name)
	if err != nil {
		return eventlog.Job{}, err
	}
	state, err := s.replayState(ctx)
	if err != nil {
		return eventlog.Job{}, err
	}
	return state.Jobs[job.Name], nil
}

// Preflight reports whether this host can start the named job's sandbox at all: the tools
// the shim would look for are looked for here. A job that runs without a sandbox needs none.
// It starts nothing; a job that passes can still be refused when it starts.
func (s *Supervisor) Preflight(name string) error {
	job, err := s.job(name)
	if err != nil {
		return err
	}
	if job.Sandbox.Mode == "off" {
		return nil
	}
	return sandboxPreflight(job.Sandbox)
}

type startMode int

const (
	startManual startMode = iota
	startOnce
	startAutomatic
)

func holdLock(path string) (*heldLock, error) {
	return createJobLock(path, false)
}

func checkStartLock(path string) (bool, error) {
	return lockBusy(createJobLock(path, true))
}

func (s *Supervisor) startUnlessStopped(ctx context.Context, name string, before eventlog.Job) error {
	err := s.startJob(ctx, name, before, startAutomatic)
	if errors.Is(err, ErrStoppedBeforeStart) {
		return nil
	}
	return err
}

func (s *Supervisor) startJob(ctx context.Context, name string, before eventlog.Job, mode startMode) (err error) {
	ctx, span := telemetry.Default().StartSpan(ctx, "supervisor.job.start", attribute.String("epitrop.job", name))
	defer func() {
		if err != nil && !errors.Is(err, ErrStoppedBeforeStart) && !errors.Is(err, ErrRunning) {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	job, err := s.job(name)
	if err != nil {
		telemetry.Default().JobRun(ctx, "failed")
		return err
	}
	busy, err := checkStartLock(s.lockPath(job.Name))
	if err != nil {
		telemetry.Default().JobRun(ctx, "failed")
		return err
	}
	if busy {
		return s.startWhileLocked(ctx, name, mode)
	}
	err = s.spawnAndAwait(ctx, job, before, mode == startAutomatic)
	if errors.Is(err, errShimBusy) {
		return s.startWhileLocked(ctx, name, mode)
	}
	if !errors.Is(err, ErrStoppedBeforeStart) {
		s.recordJobRun(ctx, err)
	}
	return err
}

func (s *Supervisor) startWhileLocked(ctx context.Context, name string, mode startMode) error {
	// A stop holds the lock through cleanup. The next reconcile can decide
	// whether an automatic start is still needed once the lock is free.
	if mode == startAutomatic {
		return nil
	}
	rec, err := loadJobRecord(s.recordPath(name))
	if err != nil {
		telemetry.Default().JobRun(ctx, "failed")
		return fmt.Errorf("%w: %s: %w", ErrBusy, name, err)
	}
	// The check speaks of signals and of a lock that may be free by now, so its text stays out.
	if validateSignalShim(s.recordTarget(name, rec)) != nil {
		telemetry.Default().JobRun(ctx, "failed")
		return fmt.Errorf("%w: %s", ErrBusy, name)
	}
	if mode == startOnce {
		return fmt.Errorf("%w: %s", ErrRunning, name)
	}
	return nil
}

func (s *Supervisor) recordJobRun(ctx context.Context, err error) {
	if err == nil {
		telemetry.Default().JobRun(ctx, "started")
		return
	}
	if errors.Is(err, ErrRefused) {
		telemetry.Default().JobRun(ctx, "refused")
		return
	}
	telemetry.Default().JobRun(ctx, "failed")
}

func (s *Supervisor) spawnAndAwait(ctx context.Context, job config.JobConfig, before eventlog.Job, unlessStopped bool) error {
	// Only shims finished before replay cannot publish a later start after that replay.
	finished := s.finishedShims(job.Name)
	state, err := s.replayState(ctx)
	if err != nil {
		return err
	}
	prior := state.Jobs[job.Name]
	if unlessStopped {
		prior.State = before.State
	}
	if s.shimWaiters.Add(1) > maxShimWaiters {
		s.shimWaiters.Add(-1)
		return fmt.Errorf("supervisor: start shim for %s: %d shims are still uncollected", job.Name, maxShimWaiters)
	}
	if !s.priorShimCapacity(job.Name, prior.ShimPID, finished) {
		s.shimWaiters.Add(-1)
		return fmt.Errorf("supervisor: start shim for %s: prior shim tracking is full", job.Name)
	}
	cmd := s.shimCmdFor(ctx, job, unlessStopped, &before)
	if unlessStopped {
		automaticShimStart("before")
	}
	if err = cmd.Start(); err != nil {
		s.shimWaiters.Add(-1)
		return fmt.Errorf("supervisor: start shim for %s: %w", job.Name, err)
	}
	shimPID := cmd.Process.Pid
	if unlessStopped {
		automaticShimStart("spawned")
	}
	result := &shimStartResult{done: make(chan struct{})}
	s.recordSpawnedShimFor(job.Name, shimPID, prior.ShimPID, finished)
	go s.collectShimFor(cmd, job.Name, result)
	return s.waitStartedFor(ctx, job.Name, prior, shimPID, unlessStopped, result)
}

func (s *Supervisor) priorShimCapacity(name string, keep int, finished map[int]bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	prior := s.priorShims[name]
	prunePriorShims(prior, keep, finished)
	// At most maxShimWaiters starts can pass this check concurrently.
	return len(prior) < maxShimWaiters
}

func (s *Supervisor) finishedShims(name string) map[int]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	finished := make(map[int]bool)
	if current := s.spawnedShim[name]; current.pid != 0 && current.done == nil {
		finished[current.pid] = true
	}
	checked := 0
	for pid, old := range s.priorShims[name] {
		if checked == maxPriorShimRecords {
			break
		}
		checked++
		if old.spawned.done == nil {
			finished[pid] = true
		}
	}
	return finished
}

func (s *Supervisor) recordSpawnedShim(name string, pid int) {
	s.recordSpawnedShimFor(name, pid, 0, nil)
}

func (s *Supervisor) recordSpawnedShimFor(name string, pid, keep int, finished map[int]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spawnedShim == nil {
		s.spawnedShim = make(map[string]spawnedShim, len(s.cfg.Jobs))
	}
	previous := s.spawnedShim[name]
	if s.priorShims == nil {
		s.priorShims = make(map[string]map[int]priorShim, len(s.cfg.Jobs))
	}
	if s.priorShims[name] == nil {
		s.priorShims[name] = make(map[int]priorShim)
	}
	if previous.pid != 0 && (previous.pid == keep || !finished[previous.pid]) {
		end, hasEnd := s.collectedShim[name]
		s.priorShims[name][previous.pid] = priorShim{spawned: previous, end: end, hasEnd: hasEnd}
	}
	s.spawnedShim[name] = spawnedShim{pid: pid, done: make(chan struct{})}
	delete(s.collectedShim, name)
}

func prunePriorShims(prior map[int]priorShim, keep int, finished map[int]bool) {
	checked := 0
	for pid := range prior {
		if checked == maxPriorShimRecords {
			break
		}
		checked++
		if pid != keep && finished[pid] {
			delete(prior, pid)
		}
	}
}

// collectShim waits for a started shim and takes its exit status. Without this the shim
// stays in the process table as a zombie for as long as the supervisor runs, one per job
// start. The wait is not tied to the caller's context: the shim outlives it on purpose. An
// exit status other than 0 is no error here, the shim reports its own failures through the
// event log and the job's log.
func (s *Supervisor) collectShim(cmd *exec.Cmd, name string) {
	s.collectShimFor(cmd, name, nil)
}

func (s *Supervisor) collectShimFor(cmd *exec.Cmd, name string, result *shimStartResult) {
	if result != nil {
		defer close(result.done)
	}
	var pid int
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	defer s.finishShimCollector(name, pid)
	err := cmd.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		reportShimError(s.errOut(), s.writeTimeout, name, err)
		return
	}
	if cmd.ProcessState != nil {
		if result != nil {
			code := cmd.ProcessState.ExitCode()
			result.stopped = code == shimExitStopped
			result.busy = code == shimExitBusy
		}
		beforeRecordCollectedShim(name, cmd.ProcessState.Pid())
	}
	s.recordCollectedShim(name, cmd.ProcessState)
}

func (s *Supervisor) finishShimCollector(name string, pid int) {
	s.mu.Lock()
	if cur, ok := s.spawnedShim[name]; ok && cur.pid == pid && cur.done != nil {
		close(cur.done)
		cur.done = nil
		s.spawnedShim[name] = cur
	} else if old, ok := s.priorShims[name][pid]; ok && old.spawned.done != nil {
		close(old.spawned.done)
		old.spawned.done = nil
		s.priorShims[name][pid] = old
	}
	s.mu.Unlock()
	s.shimWaiters.Add(-1)
}

func (s *Supervisor) recordCollectedShim(name string, state *os.ProcessState) {
	if state == nil || state.Pid() <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spawnedShim[name].pid != state.Pid() {
		if old, ok := s.priorShims[name][state.Pid()]; ok {
			old.end = collectedShim{pid: state.Pid(), sigterm: endedBySIGTERM(state), stopped: state.ExitCode() == shimExitStopped}
			old.hasEnd = true
			s.priorShims[name][state.Pid()] = old
		}
		return
	}
	if s.collectedShim == nil {
		s.collectedShim = make(map[string]collectedShim, len(s.cfg.Jobs))
	}
	s.collectedShim[name] = collectedShim{pid: state.Pid(), sigterm: endedBySIGTERM(state), stopped: state.ExitCode() == shimExitStopped}
}

func endedBySIGTERM(state *os.ProcessState) bool {
	ws, ok := state.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGTERM
}

func (s *Supervisor) Status(ctx context.Context, name string) ([]JobStatus, error) {
	if err := readyContext(ctx, "status"); err != nil {
		return nil, err
	}
	jobs, err := s.selectedJobs(name)
	if err != nil {
		return nil, err
	}
	state, err := s.replayState(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]JobStatus, 0, len(jobs))
	for i := 0; i < len(jobs); i++ {
		out = append(out, s.statusFor(jobs[i], state.Jobs[jobs[i].Name]))
	}
	return out, nil
}
