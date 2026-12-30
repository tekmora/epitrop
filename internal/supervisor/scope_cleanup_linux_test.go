// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const oldScope = "epitrop-job-0123456789abcdef.scope"

// The new job checks the manager's marker itself so late cleanup cannot pass.
func TestShimClearsPreviousScopeBeforeStart(t *testing.T) {
	for _, tc := range []struct {
		mode, refusal string
		lines         int
	}{
		{"present", "", 1}, {"gone", "", 0}, {"collecting", "", 0}, {"raced", "", 1},
		{"unreachable", "cannot query user manager", 0}, {"stuck", "still present", 0}, {"unexpected", "unexpected systemctl response", 0},
	} {
		mode := tc.mode
		t.Run(mode, func(t *testing.T) {
			cfg := validShimConfig(t, "leftover")
			dir := fakeScopeManager(t, mode)
			plantScopeRecord(t, cfg, fmt.Sprintf(`{"scope":%q,"pid":42}`, oldScope))
			cfg.Command = []string{"/bin/sh", "-c", `test ! -e "$1/live" && echo started`, "job", dir}
			err := runShim(cfg)
			log := string(mustReadLogFile(t, cfg.LogPath))
			if tc.refusal != "" {
				checkScopeRefusal(t, err, log, tc.refusal)
				return
			}
			checkScopeCleanup(t, dir, log, tc.lines)
			if err != nil || !strings.Contains(log, "started") {
				t.Fatalf("err = %v, log = %q, want start", err, log)
			}
		})
	}
}

func checkScopeCleanup(t *testing.T, dir, log string, want int) {
	t.Helper()
	calls := string(mustReadLogFile(t, filepath.Join(dir, "calls")))
	if got := strings.Count(calls, "--user kill "); got != want {
		t.Errorf("kill calls = %d, want %d", got, want)
	}
	if got := strings.Count(log, "epitrop: cleared leftover job scope "+oldScope+"\n"); got != want {
		t.Errorf("cleanup lines = %d, want %d, log = %q", got, want, log)
	}
}

func checkScopeRefusal(t *testing.T, err error, log, reason string) {
	t.Helper()
	if err == nil || !strings.Contains(log, "refused") || !strings.Contains(log, oldScope) || !strings.Contains(log, reason) || strings.Contains(log, "started") {
		t.Fatalf("err = %v, log = %q, want refusal naming old scope and %q", err, log, reason)
	}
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
 test "$MODE" != raced || exit 7 ;;
*) exit 8 ;;
esac
`
	path := filepath.Join(dir, "systemctl")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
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
		body := fmt.Sprintf(`{"scope":%q}`, scope)
		plantScopeRecord(t, cfg, body)
		if err := runShim(cfg); err == nil || !strings.Contains(err.Error(), "invalid job scope") || !fileHas(t, cfg.RecordPath, body) {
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
	plantScopeRecord(t, cfg, fmt.Sprintf(`{"pid":%d}`, pid))
	dir := fakeScopeManager(t, "present")
	original := procCgroupReadFile
	t.Cleanup(func() { procCgroupReadFile = original })
	procCgroupReadFile = func(string) ([]byte, error) { return []byte("0::/app.slice/" + oldScope + "\n"), nil }
	if err := runShim(cfg); err == nil || !strings.Contains(err.Error(), "systemctl --user kill --signal=KILL "+oldScope) {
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
		lines  int
	}{
		{"collecting", false, 0}, {"present", false, 1}, {"present", true, 1},
	} {
		t.Run(fmt.Sprintf("%s/refuse=%t", tc.mode, tc.refuse), func(t *testing.T) {
			cfg := validShimConfig(t, "cleanup")
			dir := fakeScopeManager(t, tc.mode)
			group := "/app.slice/" + oldScope
			if tc.refuse {
				group = "/outside"
			}
			original := procCgroupReadFile
			t.Cleanup(func() { procCgroupReadFile = original })
			procCgroupReadFile = func(string) ([]byte, error) { return []byte("0::" + group + "\n"), nil }
			log, err := openRotatingLog(cfg.LogPath, cfg.LogRotation)
			if err != nil {
				t.Fatal(err)
			}
			defer closeLogForShim(log)
			command := jobCommand{Argv: cfg.Command, Scope: oldScope}
			err = runBuiltJob(testContext(t), cfg, command, log)
			if (err != nil) != tc.refuse || (tc.refuse && !strings.Contains(err.Error(), "refused")) {
				t.Fatalf("runBuiltJob = %v, want refused=%t", err, tc.refuse)
			}
			checkScopeCleanup(t, dir, string(mustReadLogFile(t, cfg.LogPath)), tc.lines)
			if rec, ok := readJobRecord(cfg.RecordPath); !ok || rec.Scope != oldScope {
				t.Errorf("record = %+v, want %s", rec, oldScope)
			}
			if _, err = os.Stat(filepath.Join(dir, "live")); !os.IsNotExist(err) {
				t.Fatalf("scope remains after job: %v", err)
			}
		})
	}
}

func TestShimRefusesUnreadableRecord(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"truncated", `{"scope":`}, {"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validShimConfig(t, "broken")
			plantScopeRecord(t, cfg, tc.body)
			marker := filepath.Join(t.TempDir(), "started")
			cfg.Command = []string{"/bin/sh", "-c", `: > "$1"`, "job", marker}
			err := runShim(cfg)
			if err == nil || !strings.Contains(err.Error(), cfg.RecordPath) ||
				!strings.Contains(err.Error(), "Check that no copy of the job is running before removing the file") {
				t.Errorf("runShim = %v, want refusal naming %s and safe removal instructions", err, cfg.RecordPath)
			}
			if !fileHas(t, cfg.RecordPath, tc.body) {
				t.Error("previous record changed")
			}
			if _, err = os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("job marker stat = %v, want no start", err)
			}
		})
	}
}
