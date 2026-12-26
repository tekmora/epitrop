package releasewatch

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

func TestIntervalSkipsUntilDue(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: `[]`}
	cfg := hubConfig(t, src)
	svc, stdout := hubService(t, hub, cfg)
	mustPass(t, svc)
	stdout.Reset()
	mustPass(t, svc)
	if len(hub.queries) != 1 {
		t.Fatalf("polled %d times in 2 passes, want 1", len(hub.queries))
	}
	want := "release-watch: pass done: sources 0 polled, 0 failed; releases 0 new, 0 filed, 0 deferred; 1 sources not due\n"
	if stdout.String() != want {
		t.Errorf("second pass = %q, want %q", stdout, want)
	}

	// The poll time outlives the process, and belongs to the filters it was made with.
	restarted, _ := hubService(t, hub, cfg)
	mustPass(t, restarted)
	if len(hub.queries) != 1 {
		t.Errorf("polled again after a restart")
	}
	cfg.ReleaseWatch.Routes[0].Sources[0].HuggingFace.MaxParameters++
	mustPass(t, restarted)
	if len(hub.queries) != 2 {
		t.Errorf("polled %d times after a filter changed, want 2", len(hub.queries))
	}
}

func TestIntervalWaitsForOpenDeliveries(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	models := "[" + model("a/1", "text-ranking", 1, apache) + "," + model("a/2", "text-ranking", 1, apache) + "]"

	hub := &fakeHub{models: models}
	cfg := hubConfig(t, src)
	cfg.ReleaseWatch.PerSourceCap = 1
	svc, _ := hubService(t, hub, cfg)
	for i := 0; i < 3; i++ {
		mustPass(t, svc)
	}
	if len(hub.issues) != 2 || len(hub.queries) != 2 {
		t.Errorf("deferred: %d issues from %d polls, want 2 from 2", len(hub.issues), len(hub.queries))
	}

	hub = &fakeHub{models: models, failIssues: true}
	svc, _ = hubService(t, hub, hubConfig(t, src))
	if err := svc.RunPass(context.Background()); err == nil {
		t.Error("RunPass = nil, want the failed deliveries")
	}
	hub.failIssues = false
	mustPass(t, svc)
	if len(hub.issues) != 2 {
		t.Errorf("failed delivery: %d issues after the next pass, want 2", len(hub.issues))
	}
}

// An open delivery whose release is absent from the next poll does not keep the source due:
// that poll succeeded with nothing deferred or failed, so the interval starts and a later
// pass within the interval does not poll even after the release returns upstream.
func TestMissingOpenReleaseDoesNotKeepSourceDue(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	cfg := hubConfig(t, src)
	twoSinks(cfg, false)
	listed := "[" + model("a/1", "text-ranking", 1, apache) + "]"

	hub := &fakeHub{models: listed, failPushes: true}
	svc, _ := hubService(t, hub, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("first RunPass = nil, want failed push")
	}
	checkSeenFile(t, cfg, []string{`"pending"`}, []string{`"polled"`})

	hub.failPushes = false
	hub.models = `[]`
	mustPass(t, svc)
	if len(hub.queries) != 2 {
		t.Fatalf("polls after empty list = %d, want 2", len(hub.queries))
	}
	checkSeenFile(t, cfg, []string{`"polled"`, `"pending"`}, nil)

	hub.models = listed
	mustPass(t, svc)
	if len(hub.queries) != 2 || len(hub.pushes) != 0 {
		t.Fatalf("within interval after release returned: %d polls and %d pushes, want 2 and 0", len(hub.queries), len(hub.pushes))
	}
}

// Each way a pass can leave a match unfiled keeps the source due: the next pass polls it
// again and files the rest, and only then does the interval start.
func TestIntervalWaitsForTheActionLimits(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	models := "[" + model("a/1", "text-ranking", 1, apache) + "," + model("a/2", "text-ranking", 1, apache) + "]"
	for _, tc := range []struct {
		name       string
		maxActions int
		remaining  string
	}{
		{"max_actions_per_run", 1, ""},
		{"rate-limit throttle", 12, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := &fakeHub{models: models, remaining: tc.remaining}
			cfg := hubConfig(t, src)
			cfg.ReleaseWatch.MaxActionsPerRun = tc.maxActions
			svc, stdout := hubService(t, hub, cfg)
			mustPass(t, svc)
			if len(hub.issues) != 1 {
				t.Fatalf("first pass filed %d issues, want 1: %s", len(hub.issues), stdout)
			}
			mustPass(t, svc)
			mustPass(t, svc)
			if len(hub.issues) != 2 || len(hub.queries) != 2 {
				t.Errorf("%d issues from %d polls, want 2 from 2: %s", len(hub.issues), len(hub.queries), stdout)
			}
		})
	}
}

func TestIntervalBelongsToTheRoute(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: `[]`}
	cfg := hubConfig(t, src)
	second := cfg.ReleaseWatch.Routes[0]
	second.Name = "second"
	cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, second)
	svc, _ := hubService(t, hub, cfg)
	mustPass(t, svc)
	if len(hub.queries) != 2 {
		t.Errorf("polled %d times for 2 routes with the same filters, want 2", len(hub.queries))
	}
}

// The poll time is the start of the pass, so a schedule as long as the interval is not skipped.
func TestPollTimeIsTheStartOfThePass(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: `[]`}
	cfg := hubConfig(t, src)
	svc, _ := hubService(t, hub, cfg)
	start := time.Now().Add(-24 * time.Hour)
	for i, at := range []time.Time{start, start.Add(24*time.Hour - 2*time.Second), start.Add(24 * time.Hour)} {
		tally := passTally{start: at}
		if err := svc.processRoute(context.Background(), cfg.ReleaseWatch.Routes[0], &tally, 1); err != nil {
			t.Fatal(err)
		}
		if want := []int{1, 0, 1}[i]; tally.polled != want {
			t.Errorf("pass %d at %s polled %d sources, want %d", i, at, tally.polled, want)
		}
	}
}

func TestSeedStartsTheInterval(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: "[" + model("a/old", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, hubConfig(t, src))
	if err := svc.Seed(context.Background()); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	mustPass(t, svc)
	if len(hub.queries) != 1 || len(hub.issues) != 0 {
		t.Errorf("after a seed: %d polls and %d issues, want 1 and 0", len(hub.queries), len(hub.issues))
	}
}

func TestFailedSeedDoesNotStartTheInterval(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: `{`}
	svc, _ := hubService(t, hub, hubConfig(t, src))
	if err := svc.Seed(context.Background()); err == nil {
		t.Fatal("Seed = nil, want the failed source")
	}
	hub.models = `[]`
	mustPass(t, svc)
	if len(hub.queries) != 2 {
		t.Errorf("polled %d times, want the pass after a failed seed to poll again", len(hub.queries))
	}
}

func TestUnsavedPollTimeFailsThePass(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	svc, _ := hubService(t, &fakeHub{models: `[]`}, hubConfig(t, src))
	// A file where the state directory should be fails the save on every platform.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	svc.state.stateDir = file
	if err := svc.RunPass(context.Background()); err == nil || !strings.Contains(err.Error(), "poll-time:hf:text-ranking") {
		t.Errorf("RunPass = %v, want the unsaved poll time", err)
	}
	// The source stays due, so the pass after the repair polls and saves.
	for key, at := range svc.state.polled {
		if at != "" {
			t.Errorf("poll time of %s = %q after the failed save, want none", key, at)
		}
	}
	svc.state.stateDir = t.TempDir()
	mustPass(t, svc)
	loaded, err := LoadState(svc.state.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.polled) != 1 {
		t.Errorf("polled = %v, want one poll time", loaded.polled)
	}
}

func TestPollDueBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	state := &State{polled: map[string]string{
		"exact":  now.Add(-time.Hour).Format(time.RFC3339),
		"early":  now.Add(-time.Hour + time.Second).Format(time.RFC3339),
		"future": now.Add(time.Second).Format(time.RFC3339),
		"broken": "yesterday",
	}}
	for key, want := range map[string]bool{"exact": true, "early": false, "future": true, "broken": true, "absent": true} {
		if got := state.PollDue(key, time.Hour, now); got != want {
			t.Errorf("PollDue(%s) = %v, want %v", key, got, want)
		}
	}
}

func TestPolledPruning(t *testing.T) {
	now := time.Now()
	longest := config.MaxHuggingFaceIntervalHours * time.Hour
	state := &State{stateDir: t.TempDir(), polled: map[string]string{
		"kept":   now.Add(-longest + time.Hour).UTC().Format(time.RFC3339),
		"old":    now.Add(-longest - time.Hour).UTC().Format(time.RFC3339),
		"broken": "yesterday",
	}}
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(state.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := loaded.polled["kept"]; len(loaded.polled) != 1 || !kept {
		t.Errorf("polled = %v, want only kept", loaded.polled)
	}
}

// Without an interval the seen-set file has no field an older binary does not know.
func TestSeenFileUnchangedWithoutAnInterval(t *testing.T) {
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	cfg := hubConfig(t, rerankSource())
	svc, _ := hubService(t, hub, cfg)
	mustPass(t, svc)
	data, err := fs.ReadFile(os.DirFS(cfg.ReleaseWatch.StateDir), SeenFileName)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "polled") {
		t.Errorf("seen-set = %s, want no poll times", data)
	}
}
