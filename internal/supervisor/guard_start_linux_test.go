// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/tekmora/epitrop/internal/eventlog"
	"golang.org/x/sys/unix"
)

func TestGuardDeadlineUnknownNamesJobLog(t *testing.T) {
	var release bytes.Buffer
	err := releaseGuard(&release, preclosedFile(t))
	if !errors.Is(err, errGuardStartUnknown) || !strings.Contains(err.Error(), "job log") || release.String() != guardRelease {
		t.Fatalf("release = %q, deadline error = %v, want job log hint", release.String(), err)
	}
}

func TestGuardLaunchAttributes(t *testing.T) {
	for _, tc := range []struct {
		scoped bool
		want   unix.Signal
	}{{false, unix.SIGKILL}, {true, unix.SIGUSR1}} {
		cmd := new(exec.Cmd)
		prepareProcess(cmd, tc.scoped)
		if !cmd.SysProcAttr.Setpgid || cmd.SysProcAttr.Pdeathsig != tc.want {
			t.Errorf("scoped=%t: setpgid=%t, death=%v, want %v", tc.scoped, cmd.SysProcAttr.Setpgid, cmd.SysProcAttr.Pdeathsig, tc.want)
		}
	}
}

func TestGuardRequiresRelease(t *testing.T) {
	for _, mode := range []string{"timeout", "EOF", "wrong-byte"} {
		t.Run(mode, func(t *testing.T) {
			cmd := testGuard(t, mode, "echo started")
			cmd.Stdin = nil
			switch mode {
			case "timeout":
				if _, err := cmd.StdinPipe(); err != nil {
					t.Fatal(err)
				}
			case "EOF":
				cmd.Stdin = strings.NewReader("")
			case "wrong-byte":
				cmd.Stdin = strings.NewReader("0")
			}
			var log bytes.Buffer
			cmd.Stderr = &log
			out, err := cmd.Output()
			if exitCode(err) != 125 || string(out) != "-" || strings.Contains(log.String(), "started") || !strings.Contains(log.String(), "wait for shim") {
				t.Fatalf("guard = %v, reply %q, log %q, want refusal without start", err, out, log.String())
			}
		})
	}
}

func TestGuardStopWhileWaiting(t *testing.T) {
	for _, sig := range []unix.Signal{unix.SIGTERM, unix.SIGINT, unix.SIGHUP} {
		t.Run(unix.SignalName(sig), func(t *testing.T) { checkStopWhileWaiting(t, sig) })
	}
}

func checkStopWhileWaiting(t *testing.T, sig unix.Signal) {
	t.Helper()
	root := t.TempDir()
	cmd := testGuardIn(t, root, "inside", "echo started")
	cmd.Stdin = nil
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(func() bool {
		open, err := processHasOpenPath(cmd.Process.Pid, guardControl(root))
		if err != nil {
			t.Fatal(err)
		}
		return open
	}) {
		t.Fatal("guard never opened cgroup.kill")
	}
	if err := guardedKill(cmd.Process.Pid, sig, unix.Kill); err != nil {
		t.Fatal(err)
	}
	assertGuardSignal(t, cmd.Wait(), sig)
	if out.Len() != 0 {
		t.Fatalf("output before release: %q", out.String())
	}
}

func scopedTestCommand(t *testing.T, mode string, argv []string) jobCommand {
	t.Helper()
	cmd := testGuard(t, mode, `exec "$@"`, argv...)
	return jobCommand{Argv: cmd.Args, Env: cmd.Env, Scope: oldScope}
}

func TestGuardPublication(t *testing.T) {
	for _, mode := range []string{"inside", "missing", "no-release", "fork-error"} {
		t.Run(mode, func(t *testing.T) {
			cfg := validShimConfig(t, "publication")
			fakeScopeManager(t, "gone")
			fakeKillControl(t, "/app.slice/"+oldScope, false)
			log, err := openRotatingLog(cfg.LogPath, cfg.LogRotation)
			if err != nil {
				t.Fatal(err)
			}
			defer closeLogForShim(log)
			script := `grep -q "$2" "$1" && test /proc/self/fd/0 -ef /dev/null && echo ready`
			command := scopedTestCommand(t, mode, []string{"/bin/sh", "-c", script, "child", cfg.RecordPath, oldScope})
			err = runBuiltJob(testContext(t), cfg, command, log)
			checkGuardPublication(t, cfg, mode, err)
		})
	}
}

func TestGuardStopDuringForkKillsScope(t *testing.T) {
	root := t.TempDir()
	cmd := testGuardIn(t, root, "pending-fork", "exit 0")
	out, err := cmd.CombinedOutput()
	if err != nil || len(out) != 0 || !fileHas(t, guardControl(root), "1") {
		t.Fatalf("stop during fork: %v, output %q, want scope kill without acknowledgment", err, out)
	}
}

func checkGuardPublication(t *testing.T, cfg shimConfig, mode string, err error) {
	t.Helper()
	starts := countEvents(t, cfg.EventLogDir, "job.started")
	ready := jobLogHasLines(cfg.LogPath, "ready")
	if mode != "inside" {
		if !errors.Is(err, errGuardRefused) || !strings.Contains(err.Error(), "job log") || starts != 0 || ready || countEvents(t, cfg.EventLogDir, "job.refused") != 1 {
			t.Fatalf("guard refusal = %v, starts=%d, ready=%t", err, starts, ready)
		}
	} else if err != nil || starts != 1 || !ready {
		t.Fatalf("job requires published scope and null stdin: %v, starts=%d, ready=%t", err, starts, ready)
	}
}

func TestGuardSandboxArgvOutput(t *testing.T) {
	fakeScopeManager(t, "gone")
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	command := scopedTestCommand(t, "inside", []string{"/bin/sh", "-c", `printf 'out\n'; printf 'err\n' >&2`})
	out, err := runSandboxArgv(t, command)
	if err != nil || string(out) != "out\nerr\n" {
		t.Fatalf("guarded argv = %q, %v, want both streams without handshake", out, err)
	}
}

func TestGuardMissingReplyDrainsReason(t *testing.T) {
	cfg := validShimConfig(t, "reason")
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	fakeScopeManager(t, "gone")
	log, err := openRotatingLog(cfg.LogPath, cfg.LogRotation)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLogForShim(log)
	// Queue short log lines ahead of the diagnostic so the reader still
	// has buffered work when the guard closes stdout without acknowledging.
	backlog := filepath.Join(t.TempDir(), "backlog")
	writeRT03File(t, backlog, strings.Repeat("x\n", logReadBufferBytes))
	const script = `read -r -n 1 release || exit 2
cat "$1" >&2 || exit 3
echo "guard refused" >&2
exit 125`
	command := jobCommand{Argv: []string{"/bin/bash", "-c", script, "guard", backlog}, Scope: oldScope}
	const runs = 50
	for i := 0; i < runs; i++ {
		err = runBuiltJob(testContext(t), cfg, command, log)
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	checkGuardRuns(t, cfg.EventLogDir, cfg.LogPath, runs)
	if got := bytes.Count(mustReadLogFile(t, cfg.LogPath), []byte("guard refused\n")); got != runs {
		t.Fatalf("guard diagnostics = %d, want %d", got, runs)
	}
}

func TestGuardRefusalWriteError(t *testing.T) {
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer closeJobPipe(full)
	cmd := testGuard(t, "missing", "exit 0")
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = full, &log
	err = cmd.Run()
	if exitCode(err) != 125 || !strings.Contains(log.String(), "open scope kill control") || !strings.Contains(log.String(), unix.ENOSPC.Error()) {
		t.Fatalf("guard = %v, log %q, want both open and reply errors", err, log.String())
	}
}

func TestGuardAnswerAfterBrokenRelease(t *testing.T) {
	for _, tc := range []struct {
		reply string
		want  error
	}{{"-", errGuardRefused}, {"", errGuardStartUnknown}, {"?", errGuardStartUnknown}, {"+", nil}} {
		t.Run("reply="+tc.reply, func(t *testing.T) {
			ack, child, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer closeJobPipe(ack)
			_, err = child.WriteString(tc.reply)
			if err = errors.Join(err, child.Close()); err != nil {
				t.Fatal(err)
			}
			err = releaseGuard(preclosedFile(t), ack)
			if !errors.Is(err, tc.want) {
				t.Fatalf("reply %q after failed release = %v, want %v", tc.reply, err, tc.want)
			}
		})
	}
}

func TestGuardRefusalOrder(t *testing.T) {
	for _, tc := range []struct{ mode, reason string }{
		{"argument", "flag provided but not defined"},
		{"scope", "invalid job scope"},
		{"parent", "expected a shim pid"},
		{"prctl-error", "set parent-death signal"},
		{"missing", "open scope kill control"},
		{"no-release", "wait for shim"},
		{"fork-error", "start /bin/sh"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			// A single pipe preserves the write order across both descriptors.
			cmd := refusingGuard(t, tc.mode)
			out, err := cmd.CombinedOutput()
			if exitCode(err) != 125 || !bytes.HasSuffix(out, []byte("\n-")) || bytes.Count(out, []byte(tc.reason)) != 1 {
				t.Fatalf("guard = %v, output %q, want one %q before -", err, out, tc.reason)
			}
			// Check the descriptors separately too.
			cmd = refusingGuard(t, tc.mode)
			var log bytes.Buffer
			cmd.Stderr = &log
			out, err = cmd.Output()
			if exitCode(err) != 125 || string(out) != "-" || bytes.Count(log.Bytes(), []byte(tc.reason)) != 1 {
				t.Fatalf("guard = %v, reply %q, reason %q", err, out, log.String())
			}
		})
	}
}

func refusingGuard(t *testing.T, mode string) *exec.Cmd {
	t.Helper()
	cmd := testGuard(t, mode, "echo unexpected")
	args := argsAfterDash(cmd.Args)[2:]
	switch mode {
	case "argument":
		args[0] = "--bad-argument"
	case "scope":
		args[1] = "other.scope"
	case "parent":
		args[3] = "1"
	}
	return cmd
}

// Signal the first write to the full pipe so the test can replay events
// while the shim is still waiting for room in the log.
type guardLogPipe struct {
	*os.File
	entered chan<- struct{}
}

func (w guardLogPipe) Write(p []byte) (int, error) {
	select {
	case w.entered <- struct{}{}:
	default:
	}
	return w.File.Write(p)
}

func fullGuardLog(t *testing.T, entered chan<- struct{}) (*rotatingLog, *os.File, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeJobPipe(r); closeJobPipe(w) })
	size, err := unix.FcntlInt(r.Fd(), unix.F_GETPIPE_SZ, 0)
	if err != nil || size <= 0 {
		t.Fatalf("pipe size = %d, %v", size, err)
	}
	if err = w.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	return &rotatingLog{file: guardLogPipe{w, entered}, maxBytes: logReadBufferBytes}, r, size
}

func TestGuardKillBeforeBlockedLog(t *testing.T) {
	cfg := validShimConfig(t, "blocked")
	fakeScopeManager(t, "gone")
	command := silentGuard(guardKillFIFO(t))
	timeout := guardStartTimeout
	t.Cleanup(func() { guardStartTimeout = timeout })
	guardStartTimeout = scopeConfirmInterval
	ctx := testContext(t)
	err := withBlockedGuardLog(t, "This run counts as started.", func(log *rotatingLog) error {
		return runBuiltJob(ctx, cfg, command, log)
	}, func() { checkGuardExit(t, cfg, -1) })
	if err != nil {
		t.Fatal(err)
	}
}

func TestGuardCleanupBeforeBlockedLog(t *testing.T) {
	for _, manager := range []string{"unreachable", "present"} {
		t.Run(manager, func(t *testing.T) {
			cfg := validShimConfig(t, "cleanup")
			fakeScopeManager(t, manager)
			fakeKillControl(t, "/app.slice/"+oldScope, false)
			command := scopedTestCommand(t, "inside", cfg.Command)
			want := "epitrop: cleared leftover job scope " + oldScope
			if manager == "unreachable" {
				want = "epitrop: cleanup: "
			}
			ctx := testContext(t)
			err := withBlockedGuardLog(t, want, func(log *rotatingLog) error {
				return runBuiltJob(ctx, cfg, command, log)
			}, func() { checkGuardExit(t, cfg, 0) })
			if manager == "unreachable" {
				if err == nil || !strings.Contains(err.Error(), "cannot query user manager") {
					t.Fatalf("cleanup = %v, want manager error", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGuardRefusalBeforeBlockedLog(t *testing.T) {
	cfg := validShimConfig(t, "blocked")
	cause := errors.New("launch failed")
	err := withBlockedGuardLog(t, "epitrop: job-shim: blocked refused: launch failed", func(log *rotatingLog) error {
		return refuseJob(cfg, log.lineWriter(), cause)
	}, func() {
		if got := countEvents(t, cfg.EventLogDir, "job.refused"); got != 1 {
			t.Errorf("before unblocking log: job.refused count = %d, want 1", got)
		}
	})
	if !errors.Is(err, cause) || err.Error() != "job-shim: blocked refused: launch failed" {
		t.Fatalf("refusal = %v, want original cause and message", err)
	}
}

func checkGuardExit(t *testing.T, cfg shimConfig, code int) {
	t.Helper()
	starts := countEvents(t, cfg.EventLogDir, "job.started")
	exits := countEvents(t, cfg.EventLogDir, "job.exited")
	if starts != 1 || exits != 1 {
		t.Errorf("job.started = %d, job.exited = %d, want one each with exit %d", starts, exits, code)
		return
	}
	state, err := eventlog.Replay(testContext(t), cfg.EventLogDir, shimPublicKey(t, cfg), shimEventLogLimits(cfg, clockwork.NewRealClock()), JobReducer)
	if err != nil {
		t.Fatal(err)
	}
	got := state.Jobs[cfg.Name]
	if got.LastEvent != "job.exited" || got.LastExitCode == nil {
		t.Errorf("last event = %+v, want job.exited with code %d", got, code)
	} else if *got.LastExitCode != code {
		t.Errorf("job.exited code = %d, want %d", *got.LastExitCode, code)
	}
}

func withBlockedGuardLog(t *testing.T, line string, run func(*rotatingLog) error, check func()) error {
	t.Helper()
	entered := make(chan struct{}, 1)
	log, r, size := fullGuardLog(t, entered)
	done := make(chan error, 1)
	go func() { done <- run(log) }()
	select {
	case <-entered:
		check()
	case err := <-done:
		t.Fatalf("shim ended before writing the log: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("shim never wrote to the log")
	}
	if err := r.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(r, make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		checkGuardLogLine(t, log, r, line)
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("shim did not finish after log drain")
		return nil
	}
}

func checkGuardLogLine(t *testing.T, log *rotatingLog, r *os.File, line string) {
	t.Helper()
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(r)
	if err != nil || !bytes.Contains(body, []byte(line)) {
		t.Fatalf("after unblocking log: %q, %v, want %q", body, err, line)
	}
}
