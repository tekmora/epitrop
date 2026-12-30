// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func fakeKillControl(t *testing.T, group string, missing bool) string {
	t.Helper()
	root, read := guardCgroupRoot, procCgroupReadFile
	t.Cleanup(func() { guardCgroupRoot, procCgroupReadFile = root, read })
	guardCgroupRoot = t.TempDir()
	procCgroupReadFile = func(string) ([]byte, error) { return []byte("0::" + group + "\n"), nil }
	path := filepath.Join(guardCgroupRoot, group, "cgroup.kill")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if !missing {
		writeRT03File(t, path, "")
	}
	return path
}

func TestStopKillsRecordedScope(t *testing.T) {
	fakeScopeManager(t, "gone")
	for _, tc := range []struct {
		name, group       string
		missing, fallback bool
	}{
		{"inside", "/app.slice/" + oldScope, false, false},
		{"missing", "/app.slice/" + oldScope, true, true},
		{"wrong", "/app.slice/epitrop-job-fedcba9876543210.scope", false, true},
		{"relative", "app.slice/" + oldScope, false, true},
		{"unclean", "/other/../app.slice/" + oldScope, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := fakeKillControl(t, tc.group, tc.missing)
			job := testJob("daemon", longJobCommand(t))
			sup := testSupervisor(t, job)
			pid := sleeper(t, true)
			cfg := shimConfig{Name: job.Name, RecordPath: sup.recordPath(job.Name)}
			lock, err := holdLock(sup.lockPath(job.Name))
			if err != nil {
				t.Fatal(err)
			}
			defer closeTestHeldLock(t, lock)
			if err := writeRecord(cfg, pid, "now", oldScope); err != nil {
				t.Fatal(err)
			}
			target, err := sup.signalTarget(job)
			if err != nil {
				t.Fatal(err)
			}
			withProcCmdline(t, []string{"__job-shim", "--name", job.Name, "--record", target.RecordPath, "--lock", target.LockPath})
			signals := withRecordingSignaller(t)
			if err = killProcess(target); err != nil {
				t.Fatal(err)
			}
			checkScopeKill(t, path, tc.missing, tc.fallback, pid, *signals)
		})
	}
}

func checkScopeKill(t *testing.T, path string, missing, fallback bool, pid int, signals []recordedSignal) {
	t.Helper()
	var body []byte
	if missing {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("missing kill control was created: %v", err)
		}
	} else {
		body = mustReadLogFile(t, path)
	}
	if fallback {
		if len(body) != 0 || len(signals) != 1 || signals[0] != (recordedSignal{-pid, unix.SIGKILL}) {
			t.Fatalf("fallback: kill file %q, signals %v", body, signals)
		}
	} else if string(body) != "1" || len(signals) != 0 {
		t.Fatalf("kill file %q, signals %v, want scope kill first", body, signals)
	}
}

func TestGuardForcedKillOrder(t *testing.T) {
	for _, phase := range []string{"deadline", "grace", "failed-start"} {
		t.Run(phase, func(t *testing.T) { checkForceOrder(t, phase) })
	}
}

func guardKillFIFO(t *testing.T) string {
	t.Helper()
	path := fakeKillControl(t, "/app.slice/"+oldScope, true)
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// Keep a reader open even if a regression kills the stand-in first.
	reader, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	})
	return path
}

func checkForceOrder(t *testing.T, phase string) {
	t.Helper()
	path := guardKillFIFO(t)
	cfg := validShimConfig(t, "forced")
	cfg.StopSignal = "TERM"
	if phase == "grace" {
		cfg.StopGraceSeconds = 1
	}
	log, err := openRotatingLog(cfg.LogPath, cfg.LogRotation)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLogForShim(log)
	// The stand-in reads cgroup.kill through a FIFO. Only a guard still
	// alive when the write arrives can acknowledge it before dying by signal.
	const script = `trap '' TERM
exec 3<>"$1" || exit 2
read -r -t 10 -n 1 release || exit 3
printf +
read -r -t 10 -n 1 request <&3 || exit 4
printf %s "$request" > "$1.seen" || exit 5
test "$$" -gt 1 && kill -KILL "$$"`
	command := jobCommand{Argv: []string{"/bin/bash", "-c", script, "guard", path}, Scope: oldScope}
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	out, cmd, _, err := startConfirmedJob(ctx, cfg, command, log)
	if err != nil {
		t.Fatal(err)
	}
	defer out.abort()
	if phase == "failed-start" {
		cause := errors.New("append failed")
		if err = killAndCollect(cmd, cause); !errors.Is(err, cause) {
			t.Fatal(err)
		}
	} else {
		cancel()
		if err = cmd.Wait(); exitCode(err) != -1 {
			t.Errorf("guard status = %v, want a signal", err)
		}
	}
	if !fileHas(t, path+".seen", "1") {
		t.Fatalf("%s: guard died before scope kill", phase)
	}
}
