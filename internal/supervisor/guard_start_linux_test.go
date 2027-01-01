// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
	"golang.org/x/sys/unix"
)

func TestGuardJobEnvironment(t *testing.T) {
	sandbox := config.SandboxConfig{EnvAllow: []string{savedJobPrefix + "GODEBUG"}}
	if err := config.ValidateSandbox(sandbox); err == nil || !strings.Contains(err.Error(), "invalid name") {
		t.Fatalf("private guard name in env_allow: %v, want invalid name", err)
	}
	for _, entry := range []string{
		"GODEBUG=schedtrace=100", "GOTRACEBACK=all", "GOGC=off", "GOMEMLIMIT=64MiB",
		"GOOGLE_API_KEY=a=b", "GO=", "GODEBUG=",
	} {
		env := []string{"GOMAXPROCS=8", "LANG=C", entry, "XGO=GO"}
		guarded := guardEnv(slices.Clone(env))
		want := []string{savedJobPrefix + env[0], env[1], savedJobPrefix + entry, env[3], "GOMAXPROCS=2"}
		if !slices.Equal(guarded, want) {
			t.Errorf("guard env = %q, want %q", guarded, want)
		}
		if got := guardChildEnv(guarded); !slices.Equal(got, env) {
			t.Errorf("child env = %q, want %q", got, env)
		}
	}
}

func TestGuardSilentJobLog(t *testing.T) {
	dir := t.TempDir()
	ready := guardSyncFIFO(t, filepath.Join(dir, "ready"))
	release := guardSyncFIFO(t, filepath.Join(dir, "release"))
	const script = `test "$GODEBUG" = schedtrace=100 && printf 1 > "$1" && read -r -t 8 -n 1 < "$2"`
	cmd := testGuard(t, "inside", `exec "$@"`, "/bin/bash", "-c", script, "child", ready.Name(), release.Name())
	sandbox := config.SandboxConfig{Workspace: dir, EnvAllow: []string{"GODEBUG"}}
	cmd.Env = guardEnv(sandboxEnv(sandbox, mapLookup(map[string]string{"GODEBUG": "schedtrace=100"})))
	written := make(chan struct{}, 1)
	log := &blockedLineWriter{entered: written}
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if b, err := readGuardByte(ready); err != nil || b != "1" {
		t.Errorf("child did not confirm GODEBUG: %q, %v", b, err)
	}
	// Silence has no event. Allow three trace intervals after the child is ready.
	select {
	case <-written:
	case <-time.After(300 * time.Millisecond):
	}
	_, err := release.WriteString("1")
	if err = errors.Join(err, cmd.Wait()); err != nil {
		t.Errorf("release and wait: %v", err)
	}
	if got := log.buf.String(); got != "" {
		t.Errorf("silent job log = %.120q, want empty", got)
	}
}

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
			err = runBuiltJob(testContext(t), cfg, command, log, "")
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
	cfg.StopGraceSeconds = 10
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
		err = runBuiltJob(testContext(t), cfg, command, log, "")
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

func checkGuardExit(t *testing.T, cfg shimConfig, code int) {
	t.Helper()
	starts := countEvents(t, cfg.EventLogDir, "job.started")
	exits := countEvents(t, cfg.EventLogDir, "job.exited")
	if starts != 1 || exits != 1 {
		t.Errorf("job.started = %d, job.exited = %d, want one each with exit %d", starts, exits, code)
		return
	}
	got := replayGuardJob(t, cfg)
	if got.LastEvent != "job.exited" || got.LastExitCode == nil {
		t.Errorf("last event = %+v, want job.exited with code %d", got, code)
	} else if *got.LastExitCode != code {
		t.Errorf("job.exited code = %d, want %d", *got.LastExitCode, code)
	}
}

func replayGuardJob(t *testing.T, cfg shimConfig) eventlog.Job {
	t.Helper()
	state, err := eventlog.Replay(testContext(t), cfg.EventLogDir, shimPublicKey(t, cfg), shimEventLogLimits(cfg, clockwork.NewRealClock()), JobReducer)
	if err != nil {
		t.Fatal(err)
	}
	return state.Jobs[cfg.Name]
}

// Hold the guard in its acknowledgment until TERM is queued. The child
// must have time to finish its shutdown after both processes see TERM.
func TestGuardStopDuringAcknowledgment(t *testing.T) {
	root := t.TempDir()
	ack := guardSyncFIFO(t, filepath.Join(root, "ack"))
	progress := guardSyncFIFO(t, filepath.Join(root, "progress"))
	finish := guardSyncFIFO(t, filepath.Join(root, "finish"))
	marker := filepath.Join(root, "done")
	script := `trap 'printf t > "$1" && read -r -t 8 -n 1 < "$2" && printf done > "$3" && exit 7; exit 1' TERM
printf r > "$1"
` + boundedLoop("", testPollInterval, 500)
	cmd := testGuardIn(t, root, "stop-at-ack", `exec "$@"`, "/bin/bash", "-c", script, "child", progress.Name(), finish.Name(), marker)
	cmd.Stdout = ack
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cmd.Wait(); exitCode(err) != 7 || !fileHas(t, marker, "done") || !fileHas(t, guardControl(root), "") {
			t.Errorf("guard = %v, want marker, exit 7 and no scope kill", err)
		}
	}()
	requireGuardByte(t, ack, guardStarted)
	requireGuardByte(t, progress, "r")
	if err := guardedKill(-cmd.Process.Pid, unix.SIGTERM, unix.Kill); err != nil {
		t.Fatal(err)
	}
	requireGuardByte(t, progress, "t")
	if _, err := finish.WriteString("1"); err != nil {
		t.Fatal(err)
	}
}

func requireGuardByte(t *testing.T, pipe *os.File, want string) {
	t.Helper()
	if b, err := readGuardByte(pipe); err != nil || b != want {
		t.Fatalf("%s = %q, %v, want %q", pipe.Name(), b, err, want)
	}
}
