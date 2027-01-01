// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/broker"
	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
	"github.com/tekmora/epitrop/internal/jobfailure"
	"golang.org/x/sys/unix"
)

func eventField(t *testing.T, cfg shimConfig, typ, key string) string {
	t.Helper()
	return diagnosticField(t, shimEvent(t, cfg, typ), key)
}

func shimEvent(t *testing.T, cfg shimConfig, typ string) eventlog.Record {
	t.Helper()
	w, err := shimWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	records, err := w.ReplayAfter(testContext(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range records {
		if rec.Type != typ {
			continue
		}
		return rec
	}
	t.Fatalf("missing %s", typ)
	return eventlog.Record{}
}

func diagnosticField(t *testing.T, rec eventlog.Record, key string) string {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(rec.Payload, &fields); err != nil {
		t.Fatal(err)
	}
	field, exists := fields[key]
	if !exists {
		return ""
	}
	value, ok := field.(string)
	if !ok || value == "" || strings.ContainsAny(value, "\r\n") || len(value) > maxRefusalReasonBytes {
		t.Errorf("%s invalid %s = %q", rec.Type, key, field)
	}
	return value
}

func checkClearedScope(t *testing.T, cfg shimConfig, typ string, cleared bool) {
	t.Helper()
	want := ""
	if cleared {
		want = oldScope
	}
	if got := eventField(t, cfg, typ, "cleared_scope"); got != want {
		t.Errorf("%s cleared_scope = %q, want %q", typ, got, want)
	}
}

func checkExitCleanup(t *testing.T, cfg shimConfig, kills int) {
	t.Helper()
	want := ""
	if kills != 0 {
		want = "cleared leftover job scope " + oldScope
	}
	if got := eventField(t, cfg, "job.exited", "cleanup"); got != want {
		t.Errorf("cleanup = %q, want %q", got, want)
	}
	if got := eventField(t, cfg, "job.exited", "start"); got != "" {
		t.Errorf("confirmed start has diagnostic %q", got)
	}
	if !fileHas(t, cfg.LogPath, cfg.Command[1]+"\n") {
		t.Error("active log lost final job line")
	}
	assertPathMissing(t, cfg.LogPath+".1")
}

func TestScopeCleanupPreservesConflict(t *testing.T) {
	cfg := validShimConfig(t, "conflict")
	fakeScopeManager(t, "gone")
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	control := scopeControl
	t.Cleanup(func() { scopeControl = control })
	scopeControl = func(context.Context, string, ...string) (string, error) {
		return "", errors.Join(context.DeadlineExceeded, errors.New("manager\r\n"+strings.Repeat("x", maxRefusalReasonBytes)))
	}
	watcher, dl := watchConflict(t, cfg)
	const line = "CONFLICT (content): Merge conflict in go.sum"
	cmd := scopedTestCommand(t, "inside", []string{"/bin/sh", "-c", `echo "$1"; exit 7`, "child", line})
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	if err := runBuiltJob(testContext(t), cfg, cmd, log, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want manager timeout, got %v", err)
	}
	checkGuardExit(t, cfg, 7)
	if !fileHas(t, cfg.LogPath, line+"\n") {
		t.Error("log contains more than the conflict line")
	}
	note := eventField(t, cfg, "job.exited", "cleanup")
	if len(note) != maxRefusalReasonBytes || !strings.Contains(note, context.DeadlineExceeded.Error()) {
		t.Errorf("cleanup = %.80q (%d bytes)", note, len(note))
	}
	if err := watcher.Poll(testContext(t)); err != nil || dl.Len("rebase-conflict") != 1 {
		t.Fatalf("want one parked rebase-conflict, got %d, %v", dl.Len("rebase-conflict"), err)
	}
}

func watchConflict(t *testing.T, cfg shimConfig) (*jobfailure.Watcher, *broker.DeadLetters) {
	t.Helper()
	example, err := config.Load(testContext(t), filepath.Join("..", "..", "docs", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	spec := example.Broker.DeadLetter
	dl, err := broker.NewDeadLetters(spec.Specs(), spec.Fallback, spec.Capacity)
	if err != nil {
		t.Fatal(err)
	}
	w, err := shimWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	head := func(context.Context) (uint64, error) { return 0, nil }
	output := func(context.Context, string) (string, error) {
		body := mustReadLogFile(t, cfg.LogPath)
		return string(body[max(0, len(body)-jobfailure.MaxOutputBytes):]), nil
	}
	watcher, err := jobfailure.New(dl, w.ReplayAfter, head, w.AppendChecked, output)
	if err != nil {
		t.Fatal(err)
	}
	if err = watcher.Poll(testContext(t)); err != nil {
		t.Fatal(err)
	}
	return watcher, dl
}

type blockedGuardLog struct{ blockedLineWriter }

func (*blockedGuardLog) Close() error { return nil }

func TestGuardBlockedRefusalOutput(t *testing.T) {
	cfg := validShimConfig(t, "refusal")
	dir := fakeScopeManager(t, "present")
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	guardTimer := time.AfterFunc(15*time.Second, unblock)
	defer guardTimer.Stop()
	writer := &blockedGuardLog{blockedLineWriter{entered: entered, release: release}}
	log := &rotatingLog{file: writer, maxBytes: logReadBufferBytes}
	drain := drainRefused
	t.Cleanup(func() { drainRefused = drain })
	failed := errors.New("drain failed")
	drainRefused = func(out *jobOutput, timeout time.Duration) error {
		assertPathMissing(t, filepath.Join(dir, "live"))
		if got := countEvents(t, cfg.EventLogDir, "job.refused"); got != 1 {
			t.Errorf("refusals before drain = %d, want 1", got)
		}
		if !guardTimer.Stop() || writer.buf.String() != "" {
			t.Error("copier did not stay blocked through the refusal append")
		}
		unblock()
		return errors.Join(drain(out, timeout), failed)
	}
	err := refuseWithBlockedWriter(t, cfg, log, entered)
	if !errors.Is(err, errGuardRefused) || !errors.Is(err, failed) {
		t.Fatalf("want refusal and drain errors, got %v", err)
	}
	if err = log.Close(); err != nil {
		t.Fatal(err)
	}
	body := writer.buf.String()
	before, after, found := strings.Cut(body, "epitrop: job-shim: refusal refused: ")
	if !found || !strings.Contains(before, "start /bin/sh") || after != "see the job.refused event\n" {
		t.Fatalf("want guard output before refusal pointer, got %q", body)
	}
}

func refuseWithBlockedWriter(t *testing.T, cfg shimConfig, log *rotatingLog, entered <-chan struct{}) error {
	t.Helper()
	command := scopedTestCommand(t, "fork-error", cfg.Command)
	// Manager lookup precedes the cleanup deadline. Let the copier enter
	// Write before that deadline starts, even on a busy host.
	lookup := sandboxLookPath
	t.Cleanup(func() { sandboxLookPath = lookup })
	sandboxLookPath = func(name string) (string, error) {
		if name == "systemctl" {
			awaitWriteEntry(t, entered)
		}
		return lookup(name)
	}
	return runBuiltJob(testContext(t), cfg, command, log, "")
}

func TestGuardFlushAfterFailedRefusal(t *testing.T) {
	cfg := validShimConfig(t, "failed-refusal")
	events := filepath.Join(cfg.EventLogDir, "events")
	// Open succeeds. Append takes the lock, then fails reading the head.
	if err := os.MkdirAll(filepath.Join(events, "HEAD.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(events, ".lock")
	assertPathMissing(t, lock)
	drain := drainRefused
	t.Cleanup(func() { drainRefused = drain })
	drainRefused = func(out *jobOutput, timeout time.Duration) error {
		if _, err := os.Stat(lock); err != nil || !fileHas(t, cfg.LogPath, "") {
			t.Errorf("want append attempt and empty log before drain: %v", err)
		}
		return drain(out, timeout)
	}
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	command := jobCommand{Argv: []string{filepath.Join(t.TempDir(), "missing")}}
	err := runBuiltJob(testContext(t), cfg, command, log, "")
	if !errors.Is(err, os.ErrNotExist) || !errors.Is(err, unix.EISDIR) || !strings.Contains(err.Error(), "record refusal") {
		t.Fatalf("want launch and refusal append errors, got %v", err)
	}
	if !strings.Contains(string(mustReadLogFile(t, cfg.LogPath)), "failed-refusal refused:") {
		t.Fatal("missing refusal line")
	}
}

func TestGuardRefusalCleanupReason(t *testing.T) {
	cfg := validShimConfig(t, "refusal")
	fakeScopeManager(t, "unreachable")
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	command := scopedTestCommand(t, "fork-error", cfg.Command)
	err := runBuiltJob(testContext(t), cfg, command, log, "")
	reason := eventField(t, cfg, "job.refused", "reason")
	if strings.Contains(string(mustReadLogFile(t, cfg.LogPath)), "cannot query user manager") {
		t.Error("scope cleanup leaked into refusal line")
	}
	if !errors.Is(err, errGuardRefused) || !strings.HasPrefix(reason, errGuardRefused.Error()+"; cannot query user manager") {
		t.Fatalf("refusal = %v, reason = %q", err, reason)
	}
}

// Advance the runtime deadline at a known point in collection.
type guardDeadline struct{ context.Context }

func (c guardDeadline) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

func TestGuardDeadlineAtCollection(t *testing.T) {
	for _, phase := range []string{"after", "during"} {
		t.Run(phase, func(t *testing.T) { checkGuardDeadline(t, phase) })
	}
}

func checkGuardDeadline(t *testing.T, phase string) {
	t.Helper()
	cfg := validShimConfig(t, "deadline")
	fakeScopeManager(t, "gone")
	ctx, expire := context.WithCancel(testContext(t))
	defer expire()
	command := jobCommand{Argv: []string{"/bin/sleep", "30"}}
	want, code := "deadline", -1
	if phase == "after" {
		fakeKillControl(t, "/app.slice/"+oldScope, true)
		command = exitBeforeGroupKill(t)
		want, code = "", 7
	}
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	out, job, started, err := startConfirmedJob(guardDeadline{ctx}, cfg, command, log)
	if err != nil || started == "" {
		t.Fatalf("start: %q, %v", started, err)
	}
	expire()
	w, err := shimWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = appendStarted(w, cfg, job.Process.Pid, started, ""); err != nil {
		t.Fatal(err)
	}
	if err = waitAndRecordExit(w, cfg, job, out); err != nil {
		t.Fatal(err)
	}
	checkGuardExit(t, cfg, code)
	if got := replayGuardJob(t, cfg).LastReason; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

func TestScopeDiagnosticsReplay(t *testing.T) {
	old, current := eventlog.State{}, eventlog.State{}
	for _, tc := range []struct{ typ, fields, extra string }{
		{"job.refused", `"state":"dead","shim_pid":43,"reason":"failed"`, `"cleared_scope":"epitrop-job-0123456789abcdef.scope"`},
		{"job.started", `"state":"running","pid":42,"shim_pid":43`, `"cleared_scope":"epitrop-job-0123456789abcdef.scope"`},
		{"job.exited", `"state":"dead","code":7`, `"cleanup":"context deadline exceeded","start":"unknown"`},
	} {
		rec := eventlog.Record{Type: tc.typ, TaskID: "job", Payload: []byte("{" + tc.fields + "}")}
		var err error
		old, err = JobReducer(old, rec)
		if err != nil {
			t.Fatal(err)
		}
		rec.Payload = []byte("{" + tc.fields + "," + tc.extra + "}")
		current, err = JobReducer(current, rec)
		if err != nil || !reflect.DeepEqual(old, current) {
			t.Fatalf("%s changed replay: %+v vs %+v, %v", tc.typ, old, current, err)
		}
	}
}

func previousScopeJob(t *testing.T, mode string) shimConfig {
	t.Helper()
	cfg := validShimConfig(t, "previous")
	fakeScopeManager(t, mode)
	if err := writeTestRecord(cfg, 42, "t1", oldScope); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func refuseManagerQuery(t *testing.T, cfg shimConfig) error {
	t.Helper()
	control := scopeControl
	defer func() { scopeControl = control }()
	scopeControl = func(context.Context, string, ...string) (string, error) {
		return "", context.DeadlineExceeded
	}
	return runShim(cfg)
}

func TestScopeRefusalPreservesConflict(t *testing.T) {
	cfg := previousScopeJob(t, "gone")
	watcher, dl := watchConflict(t, cfg)
	if err := refuseManagerQuery(t, cfg); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want manager timeout, got %v", err)
	}
	if reason := eventField(t, cfg, "job.refused", "reason"); !strings.Contains(reason, context.DeadlineExceeded.Error()) {
		t.Fatalf("missing timeout in refusal reason %q", reason)
	}
	cfg.Command = []string{"/bin/sh", "-c", `echo 'CONFLICT (content): Merge conflict in go.sum'; exit 7`}
	if err := runShim(cfg); err != nil {
		t.Fatal(err)
	}
	if err := watcher.Poll(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if got := eventField(t, cfg, jobfailure.RecordType, "class"); got != "rebase-conflict" || dl.Len(got) != 1 {
		t.Fatalf("want parked rebase-conflict, got %q", got)
	}
}

func TestScopeRefusalAppendFailure(t *testing.T) {
	cfg := previousScopeJob(t, "gone")
	if err := os.MkdirAll(filepath.Join(cfg.EventLogDir, "events", "HEAD.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := refuseManagerQuery(t, cfg)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, unix.EISDIR) {
		t.Fatalf("want manager timeout and refusal append failure, got %v", err)
	}
	first, _, _ := strings.Cut(err.Error(), "\n")
	if got := string(mustReadLogFile(t, cfg.LogPath)); got != "epitrop: "+first+"\n" || !strings.Contains(got, context.DeadlineExceeded.Error()) {
		t.Fatalf("missing full refusal cause in %q", got)
	}
}

func TestScopeUnexpectedOutputPrivate(t *testing.T) {
	cfg := previousScopeJob(t, "unexpected")
	err := runShim(cfg)
	rec := shimEvent(t, cfg, "job.refused")
	reason := diagnosticField(t, rec, "reason")
	if err == nil || !strings.Contains(reason, "unexpected systemctl response for scope "+oldScope) {
		t.Fatalf("want manager response error, got %v, reason %q", err, reason)
	}
	if strings.Contains(err.Error(), "unrelated.scope") || strings.Contains(string(rec.Payload), "unrelated.scope") {
		t.Fatalf("manager output in error %v or event %q", err, reason)
	}
}

func TestScopeClearedBeforeRefusal(t *testing.T) {
	for _, phase := range []string{"proxy", "hosts", "launch"} {
		t.Run(phase, func(t *testing.T) {
			cfg := previousScopeJob(t, "present")
			missing := filepath.Join(t.TempDir(), "missing")
			want := "job-shim: start "
			switch phase {
			case "proxy":
				cfg.Sandbox = config.SandboxConfig{Mode: "enforce", Network: "proxy", Destinations: proxyTestDestinations(1)}
				t.Setenv("TMPDIR", missing)
				want = "egress proxy: "
			case "hosts":
				cfg.Sandbox = config.SandboxConfig{Mode: "enforce", Network: "none"}
				t.Setenv("TMPDIR", missing)
				want = "job-shim: hosts directory:"
			default:
				cfg.Command = []string{missing}
			}
			err := runShim(cfg)
			if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), want) {
				t.Fatalf("want %s refusal, got %v", phase, err)
			}
			checkClearedScope(t, cfg, "job.refused", true)
			if !fileHas(t, cfg.LogPath, "epitrop: "+err.Error()+"\n") {
				t.Errorf("%s refusal line lost its cause", phase)
			}
		})
	}
}
