// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
	"golang.org/x/sys/unix"
)

const oldScope = "epitrop-job-0123456789abcdef.scope"

// The new job checks the manager's marker itself so late cleanup cannot pass.
func TestShimClearsPreviousScopeBeforeStart(t *testing.T) {
	for _, tc := range []struct {
		mode, refusal string
		kills         int
	}{
		{"present", "", 1}, {"gone", "", 0}, {"collecting", "", 0}, {"raced", "", 1}, {"slow", "", 0},
		{"unreachable", "cannot query user manager", 0}, {"stuck", "still present", 0}, {"unexpected", "unexpected systemctl response", 0},
	} {
		mode := tc.mode
		t.Run(mode, func(t *testing.T) {
			cfg := validShimConfig(t, "leftover")
			dir := fakeScopeManager(t, mode)
			plantScopeRecord(t, cfg, fmt.Sprintf(`{"name":%q,"scope":%q,"pid":42}`, cfg.Name, oldScope))
			cfg.Command = []string{"/bin/sh", "-c", `test ! -e "$1/live" && echo started`, "job", dir}
			err := runShim(cfg)
			log := string(mustReadLogFile(t, cfg.LogPath))
			if tc.refusal != "" {
				checkScopeRefusal(t, cfg, err, log, tc.refusal)
				checkRecovery(t, err, cfg.RecordPath)
				return
			}
			checkScopeCleanup(t, dir, tc.kills)
			checkClearedScope(t, cfg, "job.started", tc.kills != 0)
			if err != nil || log != "started\n" {
				t.Fatalf("err = %v, log = %q, want start", err, log)
			}
		})
	}
}

func checkScopeCleanup(t *testing.T, dir string, want int) {
	t.Helper()
	calls := string(mustReadLogFile(t, filepath.Join(dir, "calls")))
	if got := strings.Count(calls, "--user kill "); got != want {
		t.Errorf("kill calls = %d, want %d", got, want)
	}
}

func checkScopeRefusal(t *testing.T, cfg shimConfig, err error, log, reason string) {
	t.Helper()
	got := eventField(t, cfg, "job.refused", "reason")
	if err == nil || !strings.Contains(err.Error(), got) || !strings.Contains(got, oldScope) || !strings.Contains(got, reason) {
		t.Fatalf("err = %v, event = %q, want refusal naming old scope and %q", err, got, reason)
	}
	if log != "epitrop: job-shim: "+cfg.Name+" refused: see the job.refused event\n" {
		t.Errorf("unexpected refusal line %q", log)
	}
	checkClearedScope(t, cfg, "job.refused", false)
}

func fakeScopeManager(t *testing.T, mode string) string {
	t.Helper()
	original := scopeCollectGrace
	t.Cleanup(func() { scopeCollectGrace = original })
	scopeCollectGrace = 100 * time.Millisecond
	dir := t.TempDir()
	if mode != "gone" {
		writeRT03File(t, filepath.Join(dir, "live"), "1")
	}
	if mode == "slow" {
		delayFirstScopeQuery(t, dir)
	}
	script := `#!/bin/sh
cd "${0%/*}" || exit 1
echo "$@" >> calls
test "$1" = --user || exit 2
for unit do :; done
test "$unit" = ` + oldScope + ` || exit 3
case "$2" in
list-units)
 test "$MODE" != unreachable || exit 4
 if test "$MODE" = unexpected; then echo unrelated.scope; exit 0; fi
 if test "$MODE" = collecting && test -e live; then
   if test -e seen; then rm live || exit 9; else : > seen || exit 10; fi
 fi
 if test -e live; then echo "$unit loaded active running"; fi ;;
kill)
 test "$3" = --signal=KILL || exit 5
 if test "$MODE" != stuck; then rm live || exit 6; fi
 if test -e survivor; then
   pid=$(cat survivor) && test "$pid" -gt 1 || exit 11
   readlink "/proc/$pid/fd/1" > held || exit 12
   /bin/kill -KILL "$pid" || exit 13
 fi
 test "$MODE" != raced || exit 7 ;;
*) exit 8 ;;
esac
`
	path := filepath.Join(dir, "systemctl")
	// #nosec G306 -- the stand-in for systemctl must be executable; it lies in a test folder
	// nosemgrep: go_file-permissions_rule-fileperm -- the stand-in for systemctl must be executable, and only its owner can use it
	err := os.WriteFile(path, []byte(script), 0o700)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MODE", mode)
	withToolLookPath(t, "systemctl", path)
	return dir
}

func plantScopeRecord(t *testing.T, cfg shimConfig, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(cfg.RecordPath), 0o700); err != nil {
		t.Fatal(err)
	}
	writeRT03File(t, cfg.RecordPath, body)
}

func TestShimRefusesInvalidScopeWithoutCallingManager(t *testing.T) {
	dir := fakeScopeManager(t, "gone")
	for _, scope := range []string{"other.scope", oldScope + ".slice", oldScope + "\n", "epitrop-job-0123456789abcdeg.scope", "epitrop-job-0123456789abcde.scope", "epitrop-job-0123456789abcdef0.scope", "--all", "*/" + oldScope} {
		cfg := validShimConfig(t, "bad")
		body := fmt.Sprintf(`{"name":%q,"scope":%q}`, cfg.Name, scope)
		plantScopeRecord(t, cfg, body)
		err := runShim(cfg)
		checkRecovery(t, err, cfg.RecordPath)
		if err == nil || !strings.Contains(err.Error(), "invalid job scope") || !fileHas(t, cfg.RecordPath, body) {
			t.Errorf("scope %q: err = %v, want refusal and intact record", scope, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
		t.Errorf("systemctl called for invalid scope: %v", err)
	}
}

func TestShimRefusesLegacyLiveScopeWithoutKilling(t *testing.T) {
	cfg := validShimConfig(t, "legacy")
	pid := sleeper(t, true)
	plantScopeRecord(t, cfg, fmt.Sprintf(`{"name":%q,"pid":%d}`, cfg.Name, pid))
	dir := fakeScopeManager(t, "present")
	original := procCgroupReadFile
	t.Cleanup(func() { procCgroupReadFile = original })
	procCgroupReadFile = func(string) ([]byte, error) { return []byte("0::/app.slice/" + oldScope + "\n"), nil }
	err := runShim(cfg)
	checkRecovery(t, err, cfg.RecordPath)
	if err == nil || !strings.Contains(err.Error(), "systemctl --user kill --signal=KILL "+oldScope) {
		t.Fatalf("err = %v, want manual cleanup command", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) || !processExists(pid) {
		t.Fatalf("legacy pid %d or scope was targeted", pid)
	}
}

func TestShimCleansScopeAfterExitOrRefusal(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		refuse bool
		kills  int
	}{
		{"collecting", false, 0}, {"present", false, 1}, {"present", true, 1},
	} {
		t.Run(fmt.Sprintf("%s/refuse=%t", tc.mode, tc.refuse), func(t *testing.T) { checkShimCleansScope(t, tc.mode, tc.refuse, tc.kills) })
	}
}

func checkShimCleansScope(t *testing.T, mode string, refuse bool, kills int) {
	t.Helper()
	cfg := validShimConfig(t, "cleanup")
	cfg.LogRotation.MaxBytes = 4096
	cfg.Command = []string{"/bin/echo", strings.Repeat("x", cfg.LogRotation.MaxBytes-2)}
	dir := fakeScopeManager(t, mode)
	group := "/app.slice/" + oldScope
	if refuse {
		group = "/outside"
	}
	control := fakeKillControl(t, group, false)
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	command := scopedTestCommand(t, "inside", cfg.Command)
	err := runBuiltJob(testContext(t), cfg, command, log, "")
	if (err != nil) != refuse || (refuse && !strings.Contains(err.Error(), "refused")) {
		t.Fatalf("runBuiltJob = %v, want refused=%t", err, refuse)
	}
	if !fileHas(t, control, "") {
		t.Error("scope kill written after manager confirmed absence")
	}
	checkScopeCleanup(t, dir, kills)
	if !refuse {
		checkExitCleanup(t, cfg, kills)
	}
	if rec, ok := readJobRecord(cfg.RecordPath); !ok || rec.Scope != oldScope {
		t.Errorf("record = %+v, want %s", rec, oldScope)
	}
	if _, err = os.Stat(filepath.Join(dir, "live")); !os.IsNotExist(err) {
		t.Fatalf("scope remains after job: %v", err)
	}
}

// The survivor holds the log pipe. Draining first would wait for the whole
// drain timeout, which ends without an error.
func TestShimEndsSurvivorBeforeDrain(t *testing.T) {
	cfg := validShimConfig(t, "survivor")
	cfg.StopGraceSeconds = 15
	dir := fakeScopeManager(t, "present")
	const script = `readlink /proc/$PPID/fd/2 > "$1/pipe" || exit 2
sleep 60 & echo $! > "$1/survivor"`
	cfg.Command = []string{"/bin/sh", "-c", script, "job", dir}
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	command := scopedTestCommand(t, "inside", cfg.Command)
	start := time.Now()
	if err := runBuiltJob(testContext(t), cfg, command, log, ""); err != nil {
		t.Fatalf("runBuiltJob = %v, want nil", err)
	}
	if took := time.Since(start); took >= shimDrainTimeout(cfg.StopGraceSeconds) {
		t.Errorf("runBuiltJob took %s, the drain waited for the survivor", took)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(mustReadLogFile(t, filepath.Join(dir, "survivor")))))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid survivor pid %d: %v", pid, err)
	}
	pipe := string(mustReadLogFile(t, filepath.Join(dir, "pipe")))
	if !strings.HasPrefix(pipe, "pipe:[") || !fileHas(t, filepath.Join(dir, "held"), pipe) {
		t.Errorf("survivor %d did not hold the guard's log pipe %q at cleanup", pid, pipe)
	}
	checkGuardExit(t, cfg, 0)
	checkScopeCleanup(t, dir, 1)
}

func TestShimCleansScopeAfterStartAppendFailure(t *testing.T) {
	cfg := validShimConfig(t, "append")
	marker := filepath.Join(t.TempDir(), "started")
	cfg.Command = []string{"/bin/sh", "-c", `printf started > "$1"`, "job", marker}
	if err := os.MkdirAll(filepath.Join(cfg.EventLogDir, "events", "HEAD.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	dir := fakeScopeManager(t, "present")
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	command := scopedTestCommand(t, "ack-after-exit", cfg.Command)
	err := runBuiltJob(testContext(t), cfg, command, log, "")
	if !errors.Is(err, unix.EISDIR) || strings.Contains(err.Error(), "record refusal") || !fileHas(t, marker, "started") {
		t.Fatalf("runBuiltJob = %v, want the start append failure", err)
	}
	checkScopeCleanup(t, dir, 1)
}

func TestJobRecordFIFO(t *testing.T) {
	for _, action := range []string{"start", "stop", "status"} {
		t.Run(action, func(t *testing.T) {
			job := testJob("fifo", []string{"/bin/true"})
			job.LogPath = filepath.Join(t.TempDir(), "fifo.log")
			sup := testSupervisor(t, job)
			path := sup.recordPath(job.Name)
			plantRecordFIFO(t, path)
			switch action {
			case "start":
				checkRecovery(t, sup.Start(testContext(t), job.Name), path)
			case "stop":
				checkRecovery(t, sup.Stop(testContext(t), job.Name), path)
			case "status":
				if st := statusOne(t, sup, job.Name); st.State != StateDead || st.PID != 0 {
					t.Errorf("status used FIFO: %+v", st)
				}
			}
		})
	}
}

func plantRecordFIFO(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// A regressed reader waits for EOF. Release it on timeout so the test
	// can report the failure and remove the FIFO before supervisor cleanup.
	// #nosec G304 -- path is the FIFO this helper just made for the test
	// nosemgrep: go_filesystem_rule-fileread -- the path is the FIFO this helper made for the test
	writer, err := os.OpenFile(path, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	closeWriter := sync.OnceFunc(func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})
	timeout := time.AfterFunc(2*time.Second, closeWriter)
	t.Cleanup(func() {
		if !timeout.Stop() {
			t.Error("blocked reading record FIFO")
		}
		closeWriter()
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
	})
}

func TestShimRefusesUnreadableRecord(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"truncated", `{"scope":`}, {"empty", ""}, {"null", `{"name":"broken","scope":null}`},
		{"object", "{}"}, {"null-record", "null"}, {"unsafe-pid", `{"name":"broken","pid":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validShimConfig(t, "broken")
			plantScopeRecord(t, cfg, tc.body)
			marker := filepath.Join(t.TempDir(), "started")
			cfg.Command = []string{"/bin/sh", "-c", `: > "$1"`, "job", marker}
			err := runShim(cfg)
			checkRecovery(t, err, cfg.RecordPath)
			if !fileHas(t, cfg.RecordPath, tc.body) {
				t.Error("previous record changed")
			}
			if _, err = os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("job marker stat = %v, want no start", err)
			}
		})
	}
}

func checkRecovery(t *testing.T, err error, path string) {
	t.Helper()
	const hint = "Check that no copy of the job is running before removing the file"
	if err == nil || !strings.Contains(err.Error(), path) || strings.Count(err.Error(), hint) != 1 {
		t.Errorf("refusal = %v, want %s and one recovery instruction", err, path)
	}
}

func TestBareRecordIgnoresReusedPIDInAnotherScope(t *testing.T) {
	cfg := validShimConfig(t, "bare")
	pid := sleeper(t, true)
	if err := writeTestRecord(cfg, pid, "2026-10-18T21:00:00Z", ""); err != nil {
		t.Fatal(err)
	}
	original := procCgroupReadFile
	t.Cleanup(func() { procCgroupReadFile = original })
	procCgroupReadFile = func(string) ([]byte, error) { return []byte("0::/app.slice/" + oldScope + "\n"), nil }
	if err := runShim(cfg); err != nil {
		t.Fatal(err)
	}
	if !processExists(pid) || countEvents(t, cfg.EventLogDir, "job.started") != 1 {
		t.Fatal("expected a start with the other job still alive")
	}
}

func TestSandboxPreflightRefusesMissingKill(t *testing.T) {
	withToolLookPath(t, "systemd-run", "/bin/true")
	withToolLookPath(t, "systemctl", "/bin/true")
	missing := filepath.Join(t.TempDir(), "kill")
	withToolLookPath(t, "/usr/bin/kill", missing)
	withToolLookPath(t, "/bin/kill", missing)
	withToolLookPath(t, "kill", "/bin/true")
	if err := sandboxPreflight(config.SandboxConfig{Network: "none"}); err == nil || !strings.Contains(err.Error(), "sandbox: kill:") {
		t.Fatalf("preflight = %v, want missing kill refusal", err)
	}
}

func TestCleanupFailurePreservesExitCode(t *testing.T) {
	cfg := validShimConfig(t, "exit")
	sup := testSupervisor(t, testJob(cfg.Name, cfg.Command))
	cfg.EventLogDir, cfg.SigningKey = sup.cfg.EventLog.Dir, sup.cfg.EventLog.SigningKeyPath
	fakeScopeManager(t, "unreachable")
	control := fakeKillControl(t, "/app.slice/"+oldScope, false)
	log, err := openRotatingLog(cfg.LogPath, cfg.LogRotation)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLogForShim(log)
	// Replace the control after launch. Only the pinned descriptor may
	// receive a write once the guard is gone.
	const script = `for fd in /proc/self/fd/*; do
  if test "$fd" -ef "$1"; then exit 8; fi
done
mv "$1" "$1.opened" && : > "$1" || exit 9
exit 7`
	command := scopedTestCommand(t, "inside", []string{"/bin/sh", "-c", script, "child", control})
	err = runBuiltJob(testContext(t), cfg, command, log, "")
	if err == nil || !strings.Contains(err.Error(), "cannot query user manager") {
		t.Fatalf("cleanup = %v, want manager error", err)
	}
	checkPinnedControl(t, control, cfg.RecordPath)
	got := eventlogJob(t, sup, cfg.Name)
	if got.LastEvent != "job.exited" || got.LastExitCode == nil || *got.LastExitCode != 7 {
		t.Fatalf("last event %q, want job.exited with code 7", got.LastEvent)
	}
}

func checkPinnedControl(t *testing.T, control, record string) {
	t.Helper()
	if !fileHas(t, control+".opened", "1") || !fileHas(t, control, "") {
		t.Error("manager unavailable: want one write to the original scope control")
	}
	if open, err := processHasOpenPath(os.Getpid(), control+".opened"); err != nil || open {
		t.Errorf("scope control still open = %t, err = %v", open, err)
	}
	if rec, ok := readJobRecord(record); !ok || rec.Scope != oldScope {
		t.Errorf("cleanup lost scope record: %+v", rec)
	}
}

// Use a real shim lock and process group. Extend the fake manager's collection
// grace past the old one-second lock wait so the test waits on scope cleanup.
func TestHelperSlowScopeShim(t *testing.T) {
	args := argsAfterDash(os.Args)
	if len(args) == 0 {
		return
	}
	mode := "inside"
	if args[0] != "__job-shim" {
		mode, args = args[0], args[1:]
	}
	cfg, err := parseShimArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := holdShimLock(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLockForShim(lock)
	log, err := openRotatingLog(cfg.LogPath, cfg.LogRotation)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLogForShim(log)
	withToolLookPath(t, "systemctl", filepath.Join(filepath.Dir(cfg.LogPath), "systemctl"))
	scopeCollectGrace = 1500 * time.Millisecond
	control := fakeKillControl(t, "/app.slice/"+oldScope, false)
	if mode == "stop-before-open" {
		removeControlOnExit(t, control, cfg.LogPath+".ready")
	}
	if mode == "slow-sync" {
		delayRecordSync(cfg.RecordPath)
	}
	if err = runBuiltJob(testContext(t), cfg, scopedTestCommand(t, mode, cfg.Command), log, ""); err != nil {
		t.Fatal(err)
	}
}

func TestStopWaitsForScopeCleanup(t *testing.T) {
	for _, phase := range []string{"before-kill", "during-cleanup"} {
		t.Run(phase, func(t *testing.T) { checkStopDuringCleanup(t, phase) })
	}
}

func checkStopDuringCleanup(t *testing.T, phase string) {
	t.Helper()
	dir := fakeScopeManager(t, "present")
	job := stopJob("always", 1, 0, []string{"/bin/sh", "-c", `trap '' TERM; echo ready; exec sleep 60`})
	job.LogPath = filepath.Join(dir, "job.log")
	job.Stop.GraceSeconds = 0
	sup := testSupervisor(t, job)
	sup.shimCommand = []string{os.Args[0], "-test.run=TestHelperSlowScopeShim", "--"}
	if err := sup.Start(testContext(t), job.Name); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(func() bool { return jobLogHasLines(job.LogPath, "ready") }) {
		t.Fatal("job never became ready")
	}
	if phase == "during-cleanup" {
		killBeforeStop(t, sup, job.Name, dir)
	}
	if err := sup.Stop(testContext(t), job.Name); err != nil {
		t.Fatal(err)
	}
	checkScopeCleanup(t, dir, 1)
	if got := eventlogJob(t, sup, job.Name); got.LastEvent != "job.stopped" {
		t.Fatalf("last event = %s, want job.stopped", got.LastEvent)
	}
}

func killBeforeStop(t *testing.T, sup *Supervisor, name, dir string) {
	t.Helper()
	pid := eventlogJob(t, sup, name).PID
	if err := guardedKill(-pid, unix.SIGKILL, unix.Kill); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(func() bool { return fileSize(filepath.Join(dir, "calls")) > 0 }) {
		t.Fatal("scope cleanup never began")
	}
}
