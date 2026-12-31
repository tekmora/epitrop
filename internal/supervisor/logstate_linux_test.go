// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

func linkLog(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func checkLogRefusal(t *testing.T, cfg shimConfig, state string) {
	t.Helper()
	err := runShim(cfg)
	for _, want := range []string{cfg.LogPath, state, "choose another log_path"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("runShim = %v, want refusal naming %q", err, want)
			break
		}
	}
	assertLockReleased(t, cfg.LockPath)
}

func TestShimLogPathExistingState(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		hardLink   bool
	}{
		{"own", "job.json", false},
		{"other", "other.json", false},
		{"lock", "job.lock", false},
		{"other lock", "other.lock", false},
		{"hard link", "other.json", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validShimConfig(t, "job")
			cfg.Command = []string{"/bin/echo", "job output"}
			state := filepath.Join(filepath.Dir(cfg.RecordPath), tc.file)
			body := fmt.Sprintf(`{"name":%q,"scope":""}`, strings.TrimSuffix(tc.file, ".json"))
			plantScopeRecord(t, withShimRecord(cfg, state), body)
			if tc.hardLink {
				cfg.LogPath = filepath.Join(filepath.Dir(cfg.EventLogDir), "job.log")
				if err := os.Link(state, cfg.LogPath); err != nil {
					t.Fatal(err)
				}
			} else {
				linkLog(t, state, cfg.LogPath)
			}
			backup := rotatedLogPath(cfg.LogPath, config.DefaultLogKeepFiles+1)
			mustWriteRawFile(t, backup, "keep")
			checkLogRefusal(t, cfg, state)
			assertFileString(t, state, body)
			assertFileString(t, backup, "keep")
			assertPathMissing(t, filepath.Join(cfg.EventLogDir, "events"))
			if state != cfg.RecordPath {
				startWithGoodLog(t, cfg, cfg.LogPath+".good", "")
			}
		})
	}
}

func TestShimLogPathMissingState(t *testing.T) {
	for _, tc := range []struct{ route, file string }{
		{"own", "job.json"},
		{"other", "other.json"},
		{"mixed case", "OtHer.JsOn"},
		{"longest name", strings.Repeat("a", 63) + ".lock"},
		{"missing lock", "other.LOCK"},
		{"chain", "job.json"},
		{"proc link", "job.json"},
		{"proc directory", "other.json"},
		{"link parent", "job.json"},
		{"missing parent", "other.json"},
		{"state as directory", "other.json"},
		{"state as directory after missing", "other.lock"},
	} {
		t.Run(tc.route, func(t *testing.T) {
			cfg := validShimConfig(t, "job")
			state := filepath.Join(filepath.Dir(cfg.RecordPath), tc.file)
			cfg.LogPath = missingStateLog(t, cfg, tc.route, state)
			if tc.route == "missing parent" {
				checkMissingLogParent(t, cfg)
			} else {
				checkLogRefusal(t, cfg, state)
			}
			assertPathMissing(t, state)
			assertPathMissing(t, filepath.Join(cfg.EventLogDir, "events"))
			good := filepath.Join(cfg.EventLogDir, "jobs", "output.log")
			startWithGoodLog(t, cfg, good, "")
			if state != cfg.RecordPath {
				assertPathMissing(t, state)
			}
		})
	}
}

func checkMissingLogParent(t *testing.T, cfg shimConfig) {
	t.Helper()
	err := runShim(cfg)
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "open log "+cfg.LogPath) {
		t.Errorf("runShim = %v, want open log %s: missing parent", err, cfg.LogPath)
	}
	assertLockReleased(t, cfg.LockPath)
}

func TestShimLogPathCleanDirectory(t *testing.T) {
	t.Run("event record", func(t *testing.T) {
		cfg := validShimConfig(t, "job")
		events := filepath.Join(cfg.EventLogDir, "events")
		cfg.LogPath = events + "/HEAD.json/../../job.log"
		checkMissingLogParent(t, cfg)
		assertPathMissing(t, events)
	})
	t.Run("dangling link", func(t *testing.T) {
		cfg := validShimConfig(t, "job")
		t.Chdir(t.TempDir())
		linkLog(t, "logs", "current")
		startWithGoodLog(t, cfg, "current/../logs/out.log", "")
		assertFileString(t, "logs/out.log", "started\n")
	})
	t.Run("sibling log", func(t *testing.T) {
		cfg := validShimConfig(t, "job")
		t.Chdir(t.TempDir())
		cfg.LogPath = "a.log/../b.log"
		checkMissingLogParent(t, cfg)
		assertPathMissing(t, "a.log")
		assertPathMissing(t, "b.log")
	})
}

func TestShimLogPathOpenOutsideCleanDirectory(t *testing.T) {
	for _, before := range []string{"", "before\n"} {
		t.Run(fmt.Sprintf("existing=%t", before != ""), func(t *testing.T) {
			cfg := validShimConfig(t, "job")
			t.Chdir(t.TempDir())
			if err := os.MkdirAll("real/logs", 0o700); err != nil {
				t.Fatal(err)
			}
			linkLog(t, "real/logs", "current")
			if before != "" {
				mustWriteRawFile(t, "real/logs/out.log", before)
			}
			startWithGoodLog(t, cfg, "current/../logs/out.log", before)
			if info, err := os.Stat("logs"); err != nil || !info.IsDir() {
				t.Fatalf("cleaned directory: %v, %v", info, err)
			}
			assertPathMissing(t, "logs/out.log")
		})
	}
}

func TestShimLogPathBesideState(t *testing.T) {
	for _, file := range []string{"build.output.json", "build.output.lock", strings.Repeat("a", 64) + ".lock"} {
		for _, kind := range []string{"missing", "existing", "directory"} {
			t.Run(file+"/"+kind, func(t *testing.T) {
				cfg := validShimConfig(t, "job")
				path := filepath.Join(filepath.Dir(cfg.RecordPath), file)
				var before string
				switch kind {
				case "existing":
					before = "before\n"
					plantScopeRecord(t, withShimRecord(cfg, path), before)
				case "directory":
					path = filepath.Join(path, "out.log")
				}
				startWithGoodLog(t, cfg, path, before)
			})
		}
	}
}

func TestShimLogPathExistingAfterMkdir(t *testing.T) {
	for _, kind := range []string{"log", "record"} {
		t.Run(kind, func(t *testing.T) {
			cfg := validShimConfig(t, "job")
			dir := filepath.Dir(cfg.EventLogDir)
			sub := filepath.Join(dir, "real", "sub")
			if err := os.MkdirAll(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			linkLog(t, sub, filepath.Join(dir, "link"))
			cfg.LogPath = dir + "/new/../link/../new/out.log"
			out := filepath.Join(dir, "real", "new", "out.log")
			if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
				t.Fatal(err)
			}
			if kind == "log" {
				mustWriteRawFile(t, out, "before\n")
				startWithGoodLog(t, cfg, cfg.LogPath, "before\n")
				assertFileString(t, out, "before\nstarted\n")
				return
			}
			state := filepath.Join(filepath.Dir(cfg.RecordPath), "other.json")
			const body = `{"name":"other","scope":""}`
			plantScopeRecord(t, withShimRecord(cfg, state), body)
			if err := os.Link(state, out); err != nil {
				t.Fatal(err)
			}
			checkLogRefusal(t, cfg, state)
			assertFileString(t, state, body)
		})
	}
}

// The path resolves only after the start created dir/new, and then it names a
// state file that does not exist yet.
func TestShimLogPathMissingStateAfterMkdir(t *testing.T) {
	cfg := validShimConfig(t, "job")
	state := filepath.Join(filepath.Dir(cfg.RecordPath), "other.json")
	dir := t.TempDir()
	for _, path := range []string{filepath.Dir(state), filepath.Join(dir, "real", "sub")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	linkLog(t, filepath.Join(dir, "real", "sub"), filepath.Join(dir, "link"))
	linkLog(t, filepath.Dir(state), filepath.Join(dir, "real", "new"))
	cfg.LogPath = dir + "/new/../link/../new/other.json"
	checkLogRefusal(t, cfg, state)
	assertPathMissing(t, state)
	startWithGoodLog(t, cfg, filepath.Join(dir, "good.log"), "")
}

func missingStateLog(t *testing.T, cfg shimConfig, route, state string) string {
	t.Helper()
	path := cfg.LogPath
	switch route {
	case "chain":
		linkLog(t, state, path+".next")
		linkLog(t, filepath.Base(path)+".next", path)
	case "proc link":
		t.Chdir(cfg.EventLogDir)
		linkLog(t, state, "link")
		return "/proc/self/cwd/link"
	case "proc directory":
		t.Chdir(cfg.EventLogDir)
		return "/proc/self/cwd/jobs/" + filepath.Base(state)
	case "link parent":
		child := filepath.Join(filepath.Dir(state), "child")
		if err := os.MkdirAll(child, 0o700); err != nil {
			t.Fatal(err)
		}
		linkLog(t, child, path)
		return path + "/../" + filepath.Base(state)
	case "state as directory":
		t.Chdir(cfg.EventLogDir)
		return "/proc/self/cwd/jobs/" + filepath.Base(state) + "/deep/out.log"
	case "state as directory after missing":
		return filepath.Dir(state) + "/missing/../" + filepath.Base(state) + "/out.log"
	case "missing parent":
		return filepath.Dir(state) + "/missing/../" + filepath.Base(state)
	default:
		linkLog(t, state, path)
	}
	return path
}

func startWithGoodLog(t *testing.T, cfg shimConfig, path, before string) {
	t.Helper()
	assertPathMissing(t, cfg.RecordPath)
	cfg.Command = []string{"/bin/echo", "started"}
	if err := runShim(withShimLog(cfg, path)); err != nil {
		t.Fatalf("start with %s: %v", path, err)
	}
	if !fileHas(t, path, before+"started\n") {
		t.Errorf("expected job output appended to %q at %s", before, path)
	}
}

func TestShimLogPathLookupErrors(t *testing.T) {
	t.Run("loop", func(t *testing.T) {
		cfg := validShimConfig(t, "job")
		linkLog(t, cfg.LogPath, cfg.LogPath)
		if err := runShim(cfg); err == nil || !strings.Contains(err.Error(), "log_path "+cfg.LogPath) {
			t.Fatalf("loop: %v", err)
		}
		startWithGoodLog(t, cfg, filepath.Join(t.TempDir(), "missing", "out.log"), "")
	})
	t.Run("state stat", func(t *testing.T) {
		cfg := validShimConfig(t, "job")
		bad := filepath.Join(filepath.Dir(cfg.RecordPath), "bad.lock")
		if err := os.MkdirAll(filepath.Dir(bad), 0o700); err != nil {
			t.Fatal(err)
		}
		linkLog(t, bad, bad)
		mustWriteRawFile(t, cfg.LogPath, "untouched")
		if err := runShim(cfg); err == nil || !strings.Contains(err.Error(), bad) {
			t.Fatalf("state lookup: %v", err)
		}
		assertFileString(t, cfg.LogPath, "untouched")
		if err := os.Remove(bad); err != nil {
			t.Fatal(err)
		}
		target := cfg.LogPath + ".target"
		linkLog(t, target, cfg.LogPath+".link")
		startWithGoodLog(t, cfg, cfg.LogPath+".link", "")
		assertFileString(t, target, "started\n")
	})
}

func TestShimLogPathReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.log")
	log := mustOpenRotatingLog(t, path, config.JobLogRotation{})
	mustCloseRotatingLog(t, log)
	state := filepath.Join(filepath.Dir(path), "out.json")
	if err := os.Rename(path, state); err != nil {
		t.Fatal(err)
	}
	linkLog(t, state, path)
	defer closeLogForShim(log)
	if err := log.writeLine([]byte("retry\n")); err == nil || !strings.Contains(err.Error(), state) {
		t.Errorf("reopen: %v", err)
	}
	assertFileString(t, state, "")
}
