package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestLoadJobLogPathProtectsJobState(t *testing.T) {
	dir := newAliasTempDir(t)
	jobs := filepath.Join(dir, "jobs")
	normal := filepath.Join(jobs, "job-a.log")
	refuse := func(t *testing.T, path, reason string) {
		t.Helper()
		assertStateLogRefused(t, dir, path, reason)
	}
	for _, tc := range []struct{ file, reason string }{
		{"job-a.json", "record"}, {"job-b.json", "record"}, {"job-b.lock", "lock"}, {"JOB-A.LOCK", "lock"},
	} {
		t.Run(tc.file, func(t *testing.T) { refuse(t, filepath.Join(jobs, tc.file), tc.reason) })
	}
	if err := loadJobStateLog(t, dir, normal); err != nil {
		t.Fatalf("log in missing directory: %v", err)
	}
	mustMkdirAlias(t, jobs)
	if err := loadJobStateLog(t, dir, normal); err != nil {
		t.Fatalf("log beside state files: %v", err)
	}
	lock := filepath.Join(jobs, "job-b.lock")
	t.Run("symlink", func(t *testing.T) {
		link := filepath.Join(newResolvedTempDir(t), "alias.log")
		mustSymlink(t, lock, link)
		refuse(t, link, "lock")
	})
	mustWriteAliasLogFile(t, lock)
	t.Run("hardlink", func(t *testing.T) {
		link := filepath.Join(dir, "alias.log")
		mustHardLink(t, lock, link)
		refuse(t, link, "lock")
	})
	t.Run("rotated", func(t *testing.T) {
		mustHardLink(t, lock, normal+fmt.Sprintf(".%d", MaxLogBackupIndex))
		if err := loadJobStateLog(t, dir, normal); err != nil {
			t.Fatalf("backup hard-linked to lock: %v", err)
		}
	})
	t.Run("record_points_to_backup", func(t *testing.T) {
		log := filepath.Join(newResolvedTempDir(t), "job.log")
		mustSymlink(t, log+".1", filepath.Join(jobs, "job-b.json"))
		t.Run("direct", func(t *testing.T) { refuse(t, log, "record") })
		mustSymlink(t, log+".target", log+".1")
		t.Run("through_link", func(t *testing.T) { refuse(t, log, "record") })
	})
}

func TestLoadJobLogPathBackupLinksToRecord(t *testing.T) {
	dir := newResolvedTempDir(t)
	log := filepath.Join(dir, "a.log")
	record := filepath.Join(dir, "jobs", "job-b.json")
	mustMkdirAlias(t, filepath.Dir(record))
	mustSymlink(t, record, log+".1")
	if err := loadJobStateLog(t, dir, log); err != nil {
		t.Fatalf("before record creation: %v", err)
	}
	mustWriteAliasLogFile(t, record)
	if err := loadJobStateLog(t, dir, log); err != nil {
		t.Fatalf("after record creation: %v", err)
	}
}

func TestLoadJobLogPathAfterMissingDirectory(t *testing.T) {
	dir := newResolvedTempDir(t)
	record := filepath.Join("jobs", "job-a.json")
	for _, tc := range []struct{ link, target string }{
		{"relative", record}, {"absolute", filepath.Join(dir, record)},
	} {
		t.Run(tc.link, func(t *testing.T) {
			mustSymlink(t, tc.target, filepath.Join(dir, tc.link))
			path := dir + "/jobs/../" + tc.link
			assertStateLogRefused(t, dir, path, "record")
		})
	}
}

func chdirJobLogAlias(t *testing.T, alias string) {
	t.Helper()
	t.Chdir(alias)
	if pwd := os.Getenv("PWD"); pwd != alias {
		t.Fatalf("PWD = %q, want linked path %q", pwd, alias)
	}
}

func TestLoadJobLogPathLinkedWorkingDirectory(t *testing.T) {
	_, dir, alias := newJobLogAliasDirs(t)
	chdirJobLogAlias(t, alias)
	mustMkdirAlias(t, "jobs")
	mustSymlink(t, ".", "p")
	mustSymlink(t, "jobs/job-a.json", "out")
	path := strings.Repeat("p/", 39) + "out"
	checkLoadWant(t, "plain", loadJobStateLog(t, dir, "plain.log"), "")
	checkLoadWant(t, "41 links", loadJobStateLog(t, dir, "p/"+path), "")
	assertStateLogRefused(t, dir, path, `job "job-a" record`)

	// Other kernels may set a different limit for one open.
	if runtime.GOOS == "linux" {
		if err := os.WriteFile("p/"+path, nil, 0o600); !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("open through 41 links = %v, want ELOOP", err)
		}
		mustWriteAliasLogFile(t, path)
		if !sameExistingFile(statExisting(path), statExisting("jobs/job-a.json")) {
			t.Fatal("open through 40 links did not create the record")
		}
	}
}

func TestLoadJobLogPathUnresolvableWorkingDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can search a directory with mode 0000")
	}
	dir := newResolvedTempDir(t)
	jobs := filepath.Join(dir, "jobs")
	record := filepath.Join(jobs, "job-a.json")
	mustMkdirAlias(t, jobs)
	locked, alias := newNestedJobLogAlias(t)
	chdirJobLogAlias(t, alias)
	mustSymlink(t, record, "out")
	mustSymlink(t, jobs, "via")
	lockTestDir(t, locked)
	for _, path := range []string{"out", "via/job-a.json/output.log"} {
		t.Run(path, func(t *testing.T) {
			err := loadJobStateLog(t, dir, path)
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("Load(%q) = %v, want permission error", path, err)
			}
			assertErrorContains(t, err, []string{"jobs/0/log_path", "cannot resolve working directory", fmt.Sprintf("%q", path)})
		})
	}
	// Relative lookup still works below the locked parent.
	mustWriteAliasLogFile(t, "out")
	if !sameExistingFile(statExisting("via/job-a.json"), statExisting(record)) {
		t.Fatal("relative paths did not reach the record")
	}
}

func loadJobStateLog(t *testing.T, dir, path string) error {
	t.Helper()
	body := fmt.Sprintf(`{"event_log":{"dir":%q},`, dir) + twoJobsLogPathConfig(path, filepath.Join(dir, "b.log"))[1:]
	_, err := Load(testContext(t), writeConfig(t, body))
	return err
}

func assertStateLogRefused(t *testing.T, dir, path, reason string) {
	t.Helper()
	err := loadJobStateLog(t, dir, path)
	if err == nil {
		t.Fatalf("accepted %s as log_path", path)
	}
	assertErrorContains(t, err, []string{"job-a", "log_path", fmt.Sprintf("%q", path), reason})
}

type rotatedNameCase struct {
	firstPath  string
	secondPath string
	rotIdx     int
	ownerIdx   int
}

func TestLoadJobLogRotatedNames(t *testing.T) {
	t.Run("rotated_name_refused", func(t *testing.T) {
		assertLiteralRotatedNamesRefused(t)
	})
	t.Run("unrelated_names_load", func(t *testing.T) {
		assertUnrelatedRotatedNamesLoad(t)
	})
	t.Run("symlinked_directory_alias_refused", func(t *testing.T) {
		assertSymlinkedDirRotatedNameRefused(t)
	})
	t.Run("link_into_rotated_names_refused", func(t *testing.T) {
		assertLinkIntoRotatedNamesRefused(t)
	})
	t.Run("symlinked_active_log_refused", func(t *testing.T) {
		assertSymlinkedActiveLogRefused(t)
	})
	t.Run("link_to_own_rotated_name_refused", func(t *testing.T) {
		assertLinkToOwnRotatedNameRefused(t)
	})
	t.Run("symlinked_rotated_name_refused", func(t *testing.T) {
		assertSymlinkedRotatedNameRefused(t)
	})
	t.Run("owner_through_directory_alias_refused", func(t *testing.T) {
		assertOwnerThroughDirAliasRefused(t)
	})
}

func assertLiteralRotatedNamesRefused(t *testing.T) {
	t.Helper()
	cases := []rotatedNameCase{
		{firstPath: "/var/log/a.log", secondPath: "/var/log/a.log.1", rotIdx: 1, ownerIdx: 0},
		{firstPath: "/var/log/a.log.1", secondPath: "/var/log/a.log", rotIdx: 0, ownerIdx: 1},
		{firstPath: "/var/log/a.log", secondPath: "/var/log/a.log.101", rotIdx: 1, ownerIdx: 0},
		{firstPath: "/var/log/a.log", secondPath: "/var/log/x/../a.log.5", rotIdx: 1, ownerIdx: 0},
	}
	for i := 0; i < len(cases); i++ {
		tc := cases[i]
		assertRotatedJobLogRefused(t, tc.firstPath, tc.secondPath, tc.rotIdx, tc.ownerIdx)
	}
}

func assertUnrelatedRotatedNamesLoad(t *testing.T) {
	t.Helper()
	pairs := [][2]string{
		{"/var/log/a.log", "/var/log/a.log.102"},
		{"/var/log/a.log", "/var/log/a.log.01"},
		{"/var/log/a.log", "/var/log/a.log.0"},
		{"/var/log/a.log", "/var/log/a.log.+1"},
		{"/var/log/a.log", "/var/log/a.log.1.1"},
		{"/var/log/a.log", "/var/log/a.log1"},
		{"/var/log/a.log", "/var/log/b.log.1"},
	}
	for i := 0; i < len(pairs); i++ {
		body := twoJobsLogPathConfig(pairs[i][0], pairs[i][1])
		if _, err := Load(testContext(t), writeConfig(t, body)); err != nil {
			t.Fatalf("Load(%q vs %q) = %v, want nil", pairs[i][0], pairs[i][1], err)
		}
	}
}

func assertSymlinkedDirRotatedNameRefused(t *testing.T) {
	t.Helper()
	root := newResolvedTempDir(t)
	realDir := filepath.Join(root, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("Mkdir(%s) = %v, want nil", realDir, err)
	}
	aliasDir := filepath.Join(root, "alias")
	if err := os.Symlink("real", aliasDir); err != nil {
		t.Fatalf("Symlink(%s) = %v, want nil", aliasDir, err)
	}
	assertRotatedJobLogRefused(t, filepath.Join(realDir, "a.log"), filepath.Join(aliasDir, "a.log.1"), 1, 0)
}

func assertLinkIntoRotatedNamesRefused(t *testing.T) {
	t.Helper()
	root := newResolvedTempDir(t)
	firstPath := filepath.Join(root, "a.log")
	secondPath := filepath.Join(root, "b.log")
	if err := os.Symlink("a.log.3", secondPath); err != nil {
		t.Fatalf("Symlink(%s) = %v, want nil", secondPath, err)
	}
	assertRotatedJobLogRefused(t, firstPath, secondPath, 1, 0)
}

func assertSymlinkedActiveLogRefused(t *testing.T) {
	t.Helper()
	root := newResolvedTempDir(t)
	firstPath := filepath.Join(root, "a.log")
	if err := os.Symlink("t.log", firstPath); err != nil {
		t.Fatalf("Symlink(%s) = %v, want nil", firstPath, err)
	}
	assertRotatedJobLogRefused(t, firstPath, filepath.Join(root, "a.log.1"), 1, 0)
}

func assertLinkToOwnRotatedNameRefused(t *testing.T) {
	t.Helper()
	root := newResolvedTempDir(t)
	firstPath := filepath.Join(root, "a.log")
	if err := os.Symlink("a.log.1", firstPath); err != nil {
		t.Fatalf("Symlink(%s) = %v, want nil", firstPath, err)
	}
	assertRotatedJobLogRefused(t, firstPath, filepath.Join(root, "z.log"), 0, 0)
}

func assertSymlinkedRotatedNameRefused(t *testing.T) {
	t.Helper()
	root := newResolvedTempDir(t)
	// The rename of a.log replaces the link a.log.1, so the entry owns the name, not its target.
	secondPath := filepath.Join(root, "a.log.1")
	if err := os.Symlink("x.log", secondPath); err != nil {
		t.Fatalf("Symlink(%s) = %v, want nil", secondPath, err)
	}
	assertRotatedJobLogRefused(t, filepath.Join(root, "a.log"), secondPath, 1, 0)
}

func assertOwnerThroughDirAliasRefused(t *testing.T) {
	t.Helper()
	root := newResolvedTempDir(t)
	realDir := filepath.Join(root, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("Mkdir(%s) = %v, want nil", realDir, err)
	}
	aliasDir := filepath.Join(root, "alias")
	if err := os.Symlink("real", aliasDir); err != nil {
		t.Fatalf("Symlink(%s) = %v, want nil", aliasDir, err)
	}
	assertRotatedJobLogRefused(t, filepath.Join(aliasDir, "a.log"), filepath.Join(realDir, "a.log.1"), 1, 0)
}

func assertRotatedJobLogRefused(t *testing.T, firstPath, secondPath string, rotIdx, ownerIdx int) {
	t.Helper()
	paths := [2]string{firstPath, secondPath}
	_, err := Load(testContext(t), writeConfig(t, twoJobsLogPathConfig(firstPath, secondPath)))
	want := fmt.Sprintf("config: jobs/%d/log_path: %q is a rotated name of jobs/%d (%q)", rotIdx, paths[rotIdx], ownerIdx, paths[ownerIdx])
	if err == nil || err.Error() != want {
		t.Fatalf("Load(%q vs %q) = %v, want %q", firstPath, secondPath, err, want)
	}
}

func TestLogPathFoldMatchesPlainWalk(t *testing.T) {
	root := newAliasTempDir(t)
	dir := filepath.Join(root, "exists")
	mustMkdirAlias(t, dir)
	mustWriteAliasLogFile(t, filepath.Join(dir, "a.log"))
	paths := []string{
		root, dir, dir + "/a.log", dir + "/A.LOG",
		dir + "/" + strings.Repeat("x.1/", 8) + "a.log",
		dir + "/" + strings.Repeat("X.1/", 8) + "A.LOG",
		dir + "/" + strings.Repeat("./", 8) + "a.log",
		dir + "/" + strings.Repeat("x/../", 8) + "a.log",
		dir + "/other/x.1/a.log", dir + "/missing/x.1/a.log",
		filepath.VolumeName(root) + string(filepath.Separator),
	}
	t.Run("existing_prefix", func(t *testing.T) {
		compareLogFolds(t, paths, statExisting)
	})
	t.Run("no_existing_ancestor", func(t *testing.T) {
		compareLogFolds(t, paths, func(string) os.FileInfo { return nil })
	})
	t.Run("link_then_parent", func(t *testing.T) {
		outside, link := newNestedJobLogAlias(t)
		open, entry, via, err := newLogFoldTable(statExisting).jobLogKeys(link + "/../x.1/a.log")
		if err != nil {
			t.Fatal(err)
		}
		compareLogFolds(t, append(via, open, entry, outside+"/X.1/A.LOG"), statExisting)
	})
}

func compareLogFolds(t *testing.T, paths []string, stat func(string) os.FileInfo) {
	t.Helper()
	folds := newLogFoldTable(stat)
	got := make([]foldedLogPath, len(paths))
	want := make([]plainLogFold, len(paths))
	for i, path := range paths {
		got[i] = folds.foldLogPath(path)
		want[i] = plainFoldLogPath(path, stat)
	}
	for i := range paths {
		for j := range paths {
			if sameFoldedLogPath(got[i], got[j]) != want[i].same(want[j]) {
				t.Fatalf("fold comparison differs from plain walk for %q and %q", paths[i], paths[j])
			}
		}
	}
}

type plainLogFold struct {
	prefix os.FileInfo
	root   string
	tail   []string
}

// Walk each path independently, keeping the names in leaf-first order.
func plainFoldLogPath(path string, stat func(string) os.FileInfo) plainLogFold {
	fold := plainLogFold{root: filepath.Clean(path)}
	for bound := len(fold.root); bound > 0; bound-- {
		parent := filepath.Dir(fold.root)
		if parent != fold.root {
			fold.tail = append(fold.tail, filepath.Base(fold.root))
		}
		fold.root, fold.prefix = parent, stat(parent)
		if fold.prefix != nil || filepath.Dir(parent) == parent {
			break
		}
	}
	return fold
}

func (fold plainLogFold) same(other plainLogFold) bool {
	if !slices.EqualFunc(fold.tail, other.tail, strings.EqualFold) {
		return false
	}
	if fold.prefix == nil && other.prefix == nil {
		return strings.EqualFold(fold.root, other.root)
	}
	return sameExistingFile(fold.prefix, other.prefix)
}
