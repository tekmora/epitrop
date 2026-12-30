// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeTestRecord(cfg shimConfig, pid int, started, scope string) error {
	ticks, err := shimStartTicks(os.Getpid())
	if err != nil {
		return err
	}
	return writeRecord(cfg, pid, started, scope, ticks)
}

func TestLoadJobRecordFileBounds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "record.json")
	if _, err := loadJobRecord(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing record: %v", err)
	}
	assertRecordNotRegular(t, dir)
	const record = `{"name":"record","pid":42}`
	body := record + strings.Repeat(" ", maxJobRecordBytes-len(record))
	if err := os.WriteFile(path, []byte(body+" "), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadJobRecord(path); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("oversized record: %v, want size error", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	assertJobRecordAtLimit(t, path)
	if runtime.GOOS != "windows" {
		link := path + ".link"
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		assertRecordNotRegular(t, link)
	}
}

func assertRecordNotRegular(t *testing.T, path string) {
	t.Helper()
	if _, err := loadJobRecord(path); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("record %s: %v, want regular file error", path, err)
	}
}

func assertJobRecordAtLimit(t *testing.T, path string) {
	t.Helper()
	if rec, err := loadJobRecord(path); err != nil || rec.PID != 42 {
		t.Errorf("record at limit %s: pid=%d, err=%v", path, rec.PID, err)
	}
}

func TestWriteRecordInterrupted(t *testing.T) {
	dir := t.TempDir()
	recordPath := filepath.Join(dir, "job.json")
	oldBody := []byte("old record\n")
	if err := os.WriteFile(recordPath, oldBody, 0o600); err != nil {
		t.Fatalf("write old record: %v", err)
	}

	origSync := recordSync
	t.Cleanup(func() { recordSync = origSync })
	simErr := errors.New("simulated sync failure")
	recordSync = func(*os.File) error { return simErr }

	cfg := shimConfig{
		Name:       "job",
		RecordPath: recordPath,
		LogPath:    filepath.Join(dir, "job.log"),
	}

	err := writeTestRecord(cfg, 42, "2026-10-18T20:00:00Z", "")
	if err == nil {
		t.Fatal("writeRecord with failing sync = nil, want error")
	}
	if !errors.Is(err, simErr) {
		t.Fatalf("err = %v, want cause %v", err, simErr)
	}

	got, err := os.ReadFile(recordPath) // #nosec G304 -- recordPath is the test record under t.TempDir
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	if !bytes.Equal(got, oldBody) {
		t.Fatalf("record content = %q, want old %q", got, oldBody)
	}

	assertNoLeftoverTemp(t, dir, "job.json")
}

func assertNoLeftoverTemp(t *testing.T, dir, wantFile string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != wantFile {
		t.Fatalf("dir entries = %v, want only %s", entries, wantFile)
	}
}

func TestWriteRecordReplacesContentAndMode(t *testing.T) {
	dir := t.TempDir()
	recordPath := filepath.Join(dir, "job.json")
	if err := os.WriteFile(recordPath, []byte("old content\n"), 0o600); err != nil {
		t.Fatalf("write old record: %v", err)
	}

	cfg := shimConfig{
		Name:       "job",
		RecordPath: recordPath,
		LogPath:    filepath.Join(dir, "job.log"),
	}

	if err := writeTestRecord(cfg, 1234, "2026-10-18T21:00:00Z", ""); err != nil {
		t.Fatalf("writeRecord() = %v, want nil", err)
	}

	got, err := os.ReadFile(recordPath) // #nosec G304 -- recordPath is the test record under t.TempDir
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	if bytes.Equal(got, []byte("old content\n")) {
		t.Fatal("writeRecord did not replace content")
	}
	if !strings.Contains(string(got), `"pid":1234`) {
		t.Fatalf("record missing pid: %s", string(got))
	}

	if !bytes.Contains(got, []byte(`"scope":""`)) {
		t.Fatalf("bare record lacks an empty scope: %s", got)
	}
	assertRecordMode(t, recordPath)
}

func assertRecordMode(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat record: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("record mode = %o, want 0600", perm)
	}
}

func TestWriteRecordRejectsFileAsStateDir(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := shimConfig{Name: "job", RecordPath: filepath.Join(blocker, "job.json")}
	if err := writeTestRecord(cfg, 42, "2026-10-18T22:00:00Z", ""); err == nil || !strings.Contains(err.Error(), "mkdir state dir") {
		t.Fatalf("writeRecord = %v, want mkdir state dir error", err)
	}
}

func TestWriteRecordCreatesMissingDir(t *testing.T) {
	dir := t.TempDir()
	recordPath := filepath.Join(dir, "missing", "nested", "job.json")

	cfg := shimConfig{
		Name:       "job",
		RecordPath: recordPath,
		LogPath:    filepath.Join(dir, "job.log"),
	}

	if err := writeTestRecord(cfg, 5678, "2026-10-18T22:00:00Z", ""); err != nil {
		t.Fatalf("writeRecord(missing dir) = %v, want nil", err)
	}

	got, err := os.ReadFile(recordPath) // #nosec G304 -- recordPath is the test record under t.TempDir
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	if !strings.Contains(string(got), `"pid":5678`) {
		t.Fatalf("record missing pid: %s", string(got))
	}
}

func TestLoadJobRecordRequiresMatchingName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.one.json")
	for _, tc := range []struct{ name, body, owner string }{
		{"missing", `{"pid":42,"scope":""}`, `""`},
		{"legacy", `{"name":"Worker.one","pid":42}`, `"Worker.one"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := loadJobRecord(path)
			if err == nil || !strings.Contains(err.Error(), "belongs to another job") ||
				!strings.Contains(err.Error(), tc.owner) || !strings.Contains(err.Error(), `"worker.one"`) {
				t.Errorf("loadJobRecord = %v, want refusal naming %s and worker.one", err, tc.owner)
			}
		})
	}
}
