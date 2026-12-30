package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadJobLogPathThroughJobState(t *testing.T) {
	for _, tc := range []struct{ name, path, owner, kind string }{
		{"missing_record", "jobs/job-b.json/output.log", "job-b", "record"},
		{"lock", "jobs/job-b.lock/output.log", "job-b", "lock"},
		{"nested", "jobs/job-b.json/sub/output.log", "job-b", "record"},
		{"own", "jobs/job-a.json/output.log", "job-a", "record"},
		{"symlink", "alias/job-b.json/output.log", "job-b", "record"},
		{"case", "JOBS/JOB-B.JSON/output.log", "job-b", "record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newAliasTempDir(t)
			path := filepath.Join(dir, tc.path)
			if tc.name == "symlink" {
				mustMkdirAlias(t, filepath.Join(dir, "jobs"))
				links := newResolvedTempDir(t)
				mustSymlink(t, filepath.Join(dir, "jobs"), filepath.Join(links, "alias"))
				path = filepath.Join(links, tc.path)
			}
			log := EventLogConfig{Dir: dir}
			state := log.JobRecordPath(tc.owner)
			if tc.kind == "lock" {
				state = log.JobLockPath(tc.owner)
			}
			want := fmt.Sprintf("config: jobs/0/log_path: job %q log %q or its rotations conflict with job %q %s %q", "job-a", path, tc.owner, tc.kind, state)
			if err := loadJobStateLog(t, dir, path); err == nil || err.Error() != want {
				t.Fatalf("Load(%q) = %v, want %q", path, err, want)
			}
		})
	}
}

func TestLoadJobLogPathMkdirThroughJobState(t *testing.T) {
	dir := newResolvedTempDir(t)
	jobs := filepath.Join(dir, "jobs")
	logs := newResolvedTempDir(t)
	sub := filepath.Join(logs, "sub")
	mustMkdirAlias(t, jobs)
	mustMkdirAlias(t, sub)
	mustMkdirAlias(t, filepath.Join(logs, "job-b.json"))
	mustMkdirAlias(t, filepath.Join(logs, "ordinary"))
	link := filepath.Join(jobs, "link")
	mustSymlink(t, sub, link)

	// The open climbs out of sub, but MkdirAll starts back in jobs.
	assertStateLogRefused(t, dir, link+"/../job-b.json/out", "record")
	t.Chdir(dir)
	assertStateLogRefused(t, dir, "jobs/link/../job-b.json/sub/out", "record")
	if err := loadJobStateLog(t, dir, "jobs/link/../ordinary/out"); err != nil {
		t.Fatalf("log outside reserved names: %v", err)
	}
}

func TestLoadJobLogPathOpenThroughJobState(t *testing.T) {
	dir := newResolvedTempDir(t)
	jobs := filepath.Join(dir, "jobs")
	sub := filepath.Join(jobs, "sub")
	logs := newResolvedTempDir(t)
	mustMkdirAlias(t, jobs)
	mustMkdirAlias(t, sub)
	mustSymlink(t, sub, filepath.Join(logs, "link"))

	// MkdirAll gets a path without the .., so only the open uses the state path.
	assertStateLogRefused(t, dir, jobs+"/job-b.json/../out", "record")
	assertStateLogRefused(t, dir, logs+"/link/../job-b.json/out", "record")
}

func TestLoadSecondJobLogPathThroughJobState(t *testing.T) {
	dir := newAliasTempDir(t)
	path := filepath.Join(dir, "jobs", "job-a.lock", "out")
	body := fmt.Sprintf(`{"event_log":{"dir":%q},`, dir) + twoJobsLogPathConfig(filepath.Join(dir, "a.log"), path)[1:]
	_, err := Load(testContext(t), writeConfig(t, body))
	if err == nil {
		t.Fatalf("accepted %s as log_path of the second job", path)
	}
	assertErrorContains(t, err, []string{"jobs/1/log_path", fmt.Sprintf("%q", path), `job "job-a" lock`})
}

func TestLoadJobLogPathBesideJobState(t *testing.T) {
	for _, tc := range []struct{ name, path string }{
		{"beside", "jobs/output.log"},
		{"prefix", "jobs/job-b.json.d/output.log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newAliasTempDir(t)
			mustMkdirAlias(t, filepath.Join(dir, "jobs"))
			mustWriteAliasLogFile(t, (EventLogConfig{Dir: dir}).JobRecordPath("job-b"))
			if err := loadJobStateLog(t, dir, filepath.Join(dir, tc.path)); err != nil {
				t.Fatalf("log beside existing record: %v", err)
			}
		})
	}
}

func TestLoadJobLogPathThroughRotatedName(t *testing.T) {
	t.Run("chained_link_through_own_rotated_name", assertChainedLinkThroughOwnRotatedName)
	t.Run("chained_link_existing_target_through_own_rotated_name", assertChainedLinkExistingTargetThroughOwnRotatedName)
	t.Run("chained_link_through_other_rotated_name", assertChainedLinkThroughOtherRotatedName)
	t.Run("existing_directory_named_as_rotated_name", assertExistingDirNamedAsRotatedName)
	t.Run("symlinked_directory_named_as_rotated_name", assertSymlinkedDirNamedAsRotatedName)
	t.Run("missing_directory_named_as_rotated_name", assertMissingDirNamedAsRotatedName)
	t.Run("chain_and_directories_outside_rotated_names_load", assertChainAndDirsOutsideRotatedNamesLoad)
}

func assertChainedLinkThroughOwnRotatedName(t *testing.T) {
	root := newResolvedTempDir(t)
	first := filepath.Join(root, "a.log")
	mid := filepath.Join(root, "a.log.1")
	mustSymlink(t, "a.log.1", first)
	mustSymlink(t, "target.log", mid)
	second := filepath.Join(root, "z.log")
	want := fmt.Sprintf("config: jobs/0/log_path: %q passes through %q, a rotated name of jobs/0 (%q)", first, mid, first)
	assertJobLogViaRefused(t, first, second, want)
}

func assertChainedLinkExistingTargetThroughOwnRotatedName(t *testing.T) {
	root := newResolvedTempDir(t)
	target := filepath.Join(root, "target.log")
	if err := os.WriteFile(target, []byte("log\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(%s) = %v, want nil", target, err)
	}
	first := filepath.Join(root, "a.log")
	mid := filepath.Join(root, "a.log.1")
	mustSymlink(t, "a.log.1", first)
	mustSymlink(t, "target.log", mid)
	second := filepath.Join(root, "z.log")
	want := fmt.Sprintf("config: jobs/0/log_path: %q passes through %q, a rotated name of jobs/0 (%q)", first, mid, first)
	assertJobLogViaRefused(t, first, second, want)
}

func assertChainedLinkThroughOtherRotatedName(t *testing.T) {
	root := newResolvedTempDir(t)
	first := filepath.Join(root, "a.log")
	second := filepath.Join(root, "c.log")
	mid := filepath.Join(root, "a.log.2")
	mustSymlink(t, "a.log.2", second)
	mustSymlink(t, "t.log", mid)
	want := fmt.Sprintf("config: jobs/1/log_path: %q passes through %q, a rotated name of jobs/0 (%q)", second, mid, first)
	assertJobLogViaRefused(t, first, second, want)
}

func assertExistingDirNamedAsRotatedName(t *testing.T) {
	root := newResolvedTempDir(t)
	rotDir := filepath.Join(root, "b.log.1")
	if err := os.Mkdir(rotDir, 0o700); err != nil {
		t.Fatalf("Mkdir(%s) = %v, want nil", rotDir, err)
	}
	first := filepath.Join(root, "b.log")
	second := filepath.Join(rotDir, "a.log")
	want := fmt.Sprintf("config: jobs/1/log_path: %q passes through %q, a rotated name of jobs/0 (%q)", second, rotDir, first)
	assertJobLogViaRefused(t, first, second, want)
}

func assertSymlinkedDirNamedAsRotatedName(t *testing.T) {
	root := newResolvedTempDir(t)
	realDir := filepath.Join(root, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("Mkdir(%s) = %v, want nil", realDir, err)
	}
	rotDir := filepath.Join(root, "b.log.1")
	mustSymlink(t, "real", rotDir)
	first := filepath.Join(root, "b.log")
	second := filepath.Join(rotDir, "a.log")
	want := fmt.Sprintf("config: jobs/1/log_path: %q passes through %q, a rotated name of jobs/0 (%q)", second, rotDir, first)
	assertJobLogViaRefused(t, first, second, want)
}

func assertMissingDirNamedAsRotatedName(t *testing.T) {
	root := newResolvedTempDir(t)
	rotDir := filepath.Join(root, "b.log.3")
	first := filepath.Join(root, "b.log")
	second := filepath.Join(rotDir, "a.log")
	want := fmt.Sprintf("config: jobs/1/log_path: %q passes through %q, a rotated name of jobs/0 (%q)", second, rotDir, first)
	assertJobLogViaRefused(t, first, second, want)
}

func assertChainAndDirsOutsideRotatedNamesLoad(t *testing.T) {
	root := newResolvedTempDir(t)
	first := filepath.Join(root, "a.log")
	mid := filepath.Join(root, "mid.log")
	mustSymlink(t, "mid.log", first)
	mustSymlink(t, "t.log", mid)
	dir := filepath.Join(root, "b.log.d")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("Mkdir(%s) = %v, want nil", dir, err)
	}
	second := filepath.Join(dir, "x.log")
	if _, err := Load(testContext(t), writeConfig(t, twoJobsLogPathConfig(first, second))); err != nil {
		t.Fatalf("Load(%q vs %q) = %v, want nil", first, second, err)
	}
}

func assertJobLogViaRefused(t *testing.T, first, second, want string) {
	t.Helper()
	_, err := Load(testContext(t), writeConfig(t, twoJobsLogPathConfig(first, second)))
	if err == nil || err.Error() != want {
		t.Fatalf("Load(%q vs %q) = %v, want %q", first, second, err, want)
	}
}

// mustSymlink creates link -> target; callers start from newResolvedTempDir,
// which skips on Windows.
func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink(%s -> %s) = %v, want nil", link, target, err)
	}
}

func TestJobLogPathDirectoryFolds(t *testing.T) {
	existing, link := newNestedJobLogAlias(t)
	root := filepath.Dir(link)
	for _, tc := range []struct {
		name, dir string
		separate  bool
	}{
		{"missing", root + "/a/b/c", false},
		{"part_existing", existing + "/a/b", false},
		{"link", link + "/a/b", false},
		{"link_parent", link + "/../a/b", true},
		{"missing_parent", root + "/a/b/../c", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.dir + "/job.log"
			rec, err := buildJobLogRecord(path, true)
			if err != nil {
				t.Fatal(err)
			}
			_, names := walkLogPath(tc.dir)
			if tc.separate {
				_, cleaned := walkLogPath(filepath.Dir(path))
				names = append(names, cleaned...)
			}
			assertLogWalkFolds(t, rec.dirs, names)
		})
	}
}

func assertLogWalkFolds(t *testing.T, dirs []foldedLogPath, names []string) {
	t.Helper()
	if len(dirs) != len(names) {
		t.Fatalf("got %d directories, want %d", len(dirs), len(names))
	}
	for i, name := range names {
		got, want := dirs[i], foldLogPath(name)
		if !sameFoldedLogPrefix(got, want) || got.root != want.root || !slices.Equal(got.tail, want.tail) {
			t.Fatalf("directory %d %q: got %+v, want %+v", i, name, got, want)
		}
	}
}

func TestLogPathDeepMissingWalk(t *testing.T) {
	const depth = 1000
	root := newAliasTempDir(t)
	_, names := walkLogPath(filepath.Join(root, strings.Repeat("x/", depth)))
	// Only the first missing name needs a full ancestor search.
	calls := 0
	dirs := foldLogWalk(names[len(names)-depth:], func(name string) foldedLogPath {
		calls++
		if calls > 1 {
			t.Fatalf("repeated ancestor search at %q", name)
		}
		return foldLogPath(name)
	})
	if len(dirs) != depth || len(dirs[depth-1].tail) != depth {
		t.Fatalf("expected %d missing directories and tail components", depth)
	}
}

func TestJobStateRecordSkipsDirs(t *testing.T) {
	log := EventLogConfig{Dir: t.TempDir()}
	for _, path := range []string{log.JobRecordPath("job"), log.JobLockPath("job")} {
		state, err := buildJobLogRecord(path, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.dirs) != 0 {
			t.Errorf("%s: folded %d unused directories", path, len(state.dirs))
		}
	}
}
