// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/broker"
	"github.com/tekmora/epitrop/internal/eventlog"
	"github.com/tekmora/epitrop/internal/jobfailure"
	"golang.org/x/sys/unix"
)

func eventField(t *testing.T, cfg shimConfig, typ, key string) string {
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
		return diagnosticField(t, rec, key)
	}
	t.Fatalf("missing %s", typ)
	return ""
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
	dl, err := broker.NewDeadLetters([]broker.ClassSpec{
		{Name: "time-limit", Signatures: []string{"context deadline exceeded"}, MaxRetries: 1},
		{Name: "rebase-conflict", Signatures: []string{`^CONFLICT \(`}},
		{Name: "other"},
	}, "other", 1)
	if err != nil {
		t.Fatal(err)
	}
	w, err := shimWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	head := func(context.Context) (uint64, error) { return 0, nil }
	output := func(context.Context, string) (string, error) {
		return string(mustReadLogFile(t, cfg.LogPath)), nil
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

func fullGuardLog(t *testing.T) (*rotatingLog, *os.File, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeJobPipe(r); closeJobPipe(w) })
	raw, err := r.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var size int
	controlErr := raw.Control(func(fd uintptr) { size, err = unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0) })
	if err = errors.Join(err, controlErr); err != nil || size <= 0 {
		t.Fatalf("pipe size = %d, %v", size, err)
	}
	until := time.Now().Add(10 * time.Second)
	if err = errors.Join(r.SetReadDeadline(until), w.SetWriteDeadline(until)); err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	return &rotatingLog{file: w, maxBytes: logReadBufferBytes}, r, size
}

func TestGuardBlockedRefusalOutput(t *testing.T) {
	cfg := validShimConfig(t, "refusal")
	dir := fakeScopeManager(t, "present")
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	command := scopedTestCommand(t, "fork-error", cfg.Command)
	log, r, size := fullGuardLog(t)
	drain := drainRefused
	t.Cleanup(func() { drainRefused = drain })
	failed := errors.New("drain failed")
	drainRefused = func(out *jobOutput, timeout time.Duration) error {
		assertPathMissing(t, filepath.Join(dir, "live"))
		if got := countEvents(t, cfg.EventLogDir, "job.refused"); got != 1 {
			t.Errorf("refusals before drain = %d, want 1", got)
		}
		if _, err := io.ReadFull(r, make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		return errors.Join(drain(out, timeout), failed)
	}
	err := runBuiltJob(testContext(t), cfg, command, log, "")
	if !errors.Is(err, errGuardRefused) || !errors.Is(err, failed) {
		t.Fatalf("want refusal and drain errors, got %v", err)
	}
	if err = log.Close(); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(r)
	before, _, found := strings.Cut(string(body), "epitrop: job-shim: refusal refused:")
	if err != nil || !found || !strings.Contains(before, "start /bin/sh") {
		t.Fatalf("want guard output before refusal line, got %q, %v", body, err)
	}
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
