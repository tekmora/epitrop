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
)

const oldScope = "epitrop-job-0123456789abcdef.scope"

// The new job checks the manager's marker itself so late cleanup cannot pass.
func TestShimClearsPreviousScopeBeforeStart(t *testing.T) {
	for _, tc := range []struct {
		mode, refusal string
		lines         int
	}{
		{"present", "", 1}, {"gone", "", 0}, {"raced", "", 1},
		{"unreachable", "cannot query user manager", 0}, {"stuck", "still present", 0}, {"unexpected", "unexpected systemctl response", 0},
	} {
		mode := tc.mode
		t.Run(mode, func(t *testing.T) {
			cfg := validShimConfig(t, "leftover")
			dir := fakeScopeManager(t, mode)
			plantScopeRecord(t, cfg, fmt.Sprintf(`{"scope":%q,"pid":42}`, oldScope))
			cfg.Command = []string{"/bin/sh", "-c", `test ! -e "$1/live" && echo started`, "job", dir}
			err := runShim(cfg)
			body, readErr := os.ReadFile(cfg.LogPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			log := string(body)
			if tc.refusal != "" {
				checkScopeRefusal(t, err, log, tc.refusal)
				return
			}
			if err != nil || !strings.Contains(log, "started") || strings.Count(log, oldScope) != tc.lines {
				t.Fatalf("err = %v, log = %q, want %d cleanup lines and start", err, log, tc.lines)
			}
		})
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
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("refuse=%t", refuse), func(t *testing.T) {
			cfg := validShimConfig(t, "cleanup")
			dir := fakeScopeManager(t, "present")
			group := "/app.slice/" + oldScope
			if refuse {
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
			if (err != nil) != refuse || (refuse && !strings.Contains(err.Error(), "refused")) {
				t.Fatalf("runBuiltJob = %v, want refused=%t", err, refuse)
			}
			if rec, ok := readJobRecord(cfg.RecordPath); !ok || rec.Scope != oldScope {
				t.Errorf("record = %+v, want %s", rec, oldScope)
			}
			if _, err = os.Stat(filepath.Join(dir, "live")); !os.IsNotExist(err) {
				t.Fatalf("scope remains after job: %v", err)
			}
		})
	}
}
