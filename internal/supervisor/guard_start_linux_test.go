// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestGuardDeadlineRefusalNamesJobLog(t *testing.T) {
	var release bytes.Buffer
	err := releaseGuard(&release, preclosedFile(t))
	if err == nil || !strings.Contains(err.Error(), "job log") || release.String() != guardRelease {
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
			out, err := cmd.CombinedOutput()
			if exitCode(err) != 125 || bytes.Contains(out, []byte("started")) || !bytes.Contains(out, []byte("wait for shim")) {
				t.Fatalf("guard = %v, %q, want refusal without start", err, out)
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
	for _, mode := range []string{"inside", "missing"} {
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
	if mode == "missing" {
		if err == nil || !strings.Contains(err.Error(), "job log") || starts != 0 || ready || countEvents(t, cfg.EventLogDir, "job.refused") != 1 {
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

func TestGuardRefusalDrainsReason(t *testing.T) {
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
		if err == nil || !strings.Contains(err.Error(), "guard did not confirm") {
			t.Fatalf("run %d: refusal = %v", i, err)
		}
	}
	if got := bytes.Count(mustReadLogFile(t, cfg.LogPath), []byte("guard refused\n")); got != runs {
		t.Fatalf("guard diagnostics = %d, want %d", got, runs)
	}
}
