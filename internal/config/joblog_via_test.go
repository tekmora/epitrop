package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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

	// The open climbs out of sub, but the cleaned directory starts back in jobs.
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

	// Only the open follows the link before climbing out of sub.
	assertStateLogRefused(t, dir, jobs+"/job-b.json/../out", "record")
	assertStateLogRefused(t, dir, logs+"/link/../job-b.json/out", "record")
	assertStateLogRefused(t, dir, logs+"/missing/../link/../job-b.json/out", "record")
}

func TestLoadJobLogPathReservedName(t *testing.T) {
	dir := newAliasTempDir(t)
	for _, tc := range []struct{ path, name string }{
		{"jobs/output.json", "output.json"},
		{"JOBS/Other.LOCK", "Other.LOCK"},
		{"jobs/output.json/out.log", "output.json"},
		{"jobs/" + strings.Repeat("x", 63) + ".lock", strings.Repeat("x", 63) + ".lock"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			assertStateLogRefused(t, dir, filepath.Join(dir, tc.path), fmt.Sprintf("reserved job state name %q", tc.name))
		})
	}
}

func TestLoadJobLogPathReservedLink(t *testing.T) {
	dir := newResolvedTempDir(t)
	jobs := filepath.Join(dir, "jobs")
	mustMkdirAlias(t, jobs)
	mustSymlink(t, "jobs/output.json", filepath.Join(dir, "out"))
	mustSymlink(t, "../out.log", filepath.Join(jobs, "entry.lock"))
	mustSymlink(t, "../sub", filepath.Join(jobs, "link"))
	mustSymlink(t, "jobs", filepath.Join(dir, "alias"))
	for _, tc := range []struct{ path, name string }{
		{"out", "output.json"},
		{"jobs/entry.lock", "entry.lock"},
		{"alias/other.lock", "other.lock"},
		{"jobs/output.json/../out.log", "output.json"},
		{"jobs/link/../other.lock/out.log", "other.lock"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			assertStateLogRefused(t, dir, dir+"/"+tc.path, fmt.Sprintf("reserved job state name %q", tc.name))
		})
	}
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
		{"extra dot", "jobs/build.output.json"},
		{"too long", "jobs/" + strings.Repeat("a", 64) + ".json"},
		{"rotation", "jobs/x.json.1"},
		{"nested", "jobs/logs/output.json"},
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

func TestLogPathStatsEachDirectoryOnce(t *testing.T) {
	const depth = 128
	root := newAliasTempDir(t)
	dir := filepath.Join(root, strings.Repeat("x.1/", depth))
	calls := make(map[string]int)
	folds := newLogFoldTable(func(path string) os.FileInfo {
		calls[path]++
		if calls[path] > 1 {
			t.Fatalf("stat called twice for %q", path)
		}
		return statExisting(path)
	})
	for _, name := range []string{"a.log", "b.log"} {
		if _, err := folds.buildJobLogRecord(filepath.Join(dir, name), true); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 64; i++ {
		folds.foldLogPath(filepath.Join(dir, fmt.Sprintf("%d.log", i)))
	}
	for i := 0; i <= depth; i++ {
		if calls[dir] != 1 {
			t.Fatalf("stat(%q) called %d times, want once", dir, calls[dir])
		}
		dir = filepath.Dir(dir)
	}
}

func TestLogPathKeepsRepeatedDirectoryOnce(t *testing.T) {
	dir := filepath.Join(newAliasTempDir(t), "job.json")
	folds := newLogFoldTable(statExisting)
	want := folds.foldLogPath(dir)
	for _, step := range []string{"./", "x/../"} {
		path := dir + "/" + step + step + "job.lock"
		rec, err := folds.buildJobLogRecord(path, true)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, got := range rec.dirs {
			if sameFoldedLogPath(got, want) {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%q: kept %q %d times, want once", path, dir, count)
		}
	}
}

func TestLoadJobLogPathThroughRecordSymlink(t *testing.T) {
	dir := newResolvedTempDir(t)
	record := (EventLogConfig{Dir: dir}).JobRecordPath("job-b")
	target := filepath.Join(dir, "run.state")
	mustMkdirAlias(t, filepath.Dir(record))
	mustSymlink(t, target, record)
	upper := filepath.Join(dir, "jobs", "JOB-B.JSON")
	alias := filepath.Join(dir, "alias")
	mustSymlink(t, upper, alias)
	for _, path := range []string{target, record, upper, alias} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			assertStateLogRefused(t, dir, path, `job "job-b" record`)
			assertStateLogRefused(t, dir, filepath.Join(path, "out"), "record")
		})
	}
}

func TestLogPathResolvesEachCandidateOnce(t *testing.T) {
	dir := filepath.Join(newAliasTempDir(t), strings.Repeat("x/", 64))
	if err := os.MkdirAll(filepath.Join(dir, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	log := EventLogConfig{Dir: dir}
	jobs := []JobConfig{
		{Name: "job-a", LogPath: filepath.Join(dir, "a.log")},
		{Name: "job-b", LogPath: filepath.Join(dir, "b.log")},
	}
	calls := make(map[string]int)
	folds := newLogFoldTable(statExisting)
	folds.resolve = func(path string) logPathStep {
		calls[path]++
		if calls[path] > 1 {
			t.Fatalf("resolved %q twice", path)
		}
		return resolveLogPathStep(path)
	}
	if err := folds.validateJobLogPaths(jobs, log); err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		for _, path := range []string{job.LogPath, log.JobRecordPath(job.Name), log.JobLockPath(job.Name)} {
			_, walked := walkLogPath(path)
			for _, candidate := range walked {
				if calls[candidate] != 1 {
					t.Fatalf("resolved %q %d times, want once", candidate, calls[candidate])
				}
			}
		}
	}
}

func TestLoadJobLogPathStepLimitBeforeRecord(t *testing.T) {
	_, alias := newNestedJobLogAlias(t)
	dir := filepath.Dir(alias)
	mustMkdirAlias(t, filepath.Join(dir, "jobs"))
	dots, links := 1500, 3
	if runtime.GOOS != "linux" {
		// Keep targets short on systems with a smaller symlink size limit.
		dots, links = 399, 11
	}
	mustSymlink(t, strings.Repeat("./", dots)+".", filepath.Join(dir, "p"))
	mustSymlink(t, "jobs/job-a.json", filepath.Join(dir, "out"))
	tail := strings.Repeat("p/", links) + "out"
	const want = "config: jobs/0/log_path: path takes more than 4096 steps to resolve"
	// Only the cleaned directory reaches p in the second case.
	for _, path := range []string{filepath.Join(dir, tail), alias + "/../" + tail} {
		if err := loadJobStateLog(t, dir, path); err == nil || err.Error() != want {
			t.Errorf("Load(%q) = %v, want %q", path, err, want)
		}
	}
}

// Leave exactly one step for the final name. Each p costs one link and 400 dots.
func logPathWithOneStepLeft(t *testing.T, dir string) string {
	t.Helper()
	mustSymlink(t, strings.Repeat("./", 399)+".", filepath.Join(dir, "p"))
	prefix := filepath.Join(dir, strings.Repeat("p/", 9), "q")
	dots := maxLogPathResolveSteps - len(splitLogPathComponents(prefix)) - 9*400 - 1
	mustSymlink(t, strings.Repeat("./", dots-1)+".", filepath.Join(dir, "q"))
	return prefix
}

func TestLoadJobLogPathExactlyAtStepLimit(t *testing.T) {
	dir := newResolvedTempDir(t)
	path := filepath.Join(logPathWithOneStepLeft(t, dir), "out")
	if err := loadJobStateLog(t, dir, path); err != nil {
		t.Fatalf("Load at step limit: %v", err)
	}
}

func TestLoadJobStateLogPathPastStepLimit(t *testing.T) {
	dir := newResolvedTempDir(t)
	// The jobs directory uses the last step. Its record needs one more.
	eventDir := logPathWithOneStepLeft(t, dir)
	body := fmt.Sprintf(`{"event_log":{"dir":%q},`, eventDir) + twoJobsLogPathConfig(dir+"/a.log", dir+"/b.log")[1:]
	_, err := Load(testContext(t), writeConfig(t, body))
	const want = `config: job "job-a" record: path takes more than 4096 steps to resolve`
	if err == nil || err.Error() != want {
		t.Fatalf("Load = %v, want %q", err, want)
	}
}
