package releasewatch

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

// twoSinks gives the first route an issue sink and an ntfy sink, in that order or reversed.
func twoSinks(cfg config.Config, ntfyFirst bool) {
	sinks := []config.ReleaseWatchSink{
		{GitHubIssue: &config.GitHubIssueSink{Repo: "owner/consumer"}},
		{Ntfy: &config.NtfySink{Topic: "topic"}},
	}
	if ntfyFirst {
		slices.Reverse(sinks)
	}
	cfg.ReleaseWatch.Routes[0].Sinks = sinks
}

func seenFile(t *testing.T, cfg config.Config) string {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS(cfg.ReleaseWatch.StateDir), SeenFileName)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A sink that failed gets the item on the next pass, also of a new process and with an
// interval set; the sink that has it does not get it again.
func TestFailedSinkIsRetriedAlone(t *testing.T) {
	for _, ntfyFirst := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("ntfy first %t, restart %t", ntfyFirst, restart), func(t *testing.T) { checkFailedSinkRetry(t, ntfyFirst, restart) })
		}
	}
}

func checkFailedSinkRetry(t *testing.T, ntfyFirst, restart bool) {
	t.Helper()
	src := rerankSource()
	src.IntervalHours = 24
	cfg := hubConfig(t, src)
	twoSinks(cfg, ntfyFirst)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: !ntfyFirst, failIssues: ntfyFirst}
	svc, _ := hubService(t, hub, cfg)
	if err := svc.RunPass(context.Background()); err == nil || !strings.Contains(err.Error(), "delivery:hf:a/m") {
		t.Fatalf("RunPass = %v, want the failed delivery", err)
	}
	checkSeenFile(t, cfg, []string{`"pending"`}, []string{`"polled"`, "ntfy:topic"})

	hub.failPushes, hub.failIssues = false, false
	if restart {
		svc, _ = hubService(t, hub, cfg)
	}
	mustPass(t, svc)
	checkSeenFile(t, cfg, []string{`"polled"`}, []string{`"pending"`})
	mustPass(t, svc)
	if len(hub.issues) != 1 || len(hub.pushes) != 1 || len(hub.queries) != 2 {
		t.Errorf("%d issues, %d pushes, %d polls, want 1, 1 and 2", len(hub.issues), len(hub.pushes), len(hub.queries))
	}
}

// checkSeenFile checks what the seen-set file holds and what it does not.
func checkSeenFile(t *testing.T, cfg config.Config, held, absent []string) {
	t.Helper()
	state := seenFile(t, cfg)
	for _, text := range held {
		if !strings.Contains(state, text) {
			t.Errorf("state = %s, want it to hold %s", state, text)
		}
	}
	for _, text := range absent {
		if strings.Contains(state, text) {
			t.Errorf("state = %s, want it without %s", state, text)
		}
	}
}

// A half delivered item whose missing sink left the configuration is done.
func TestPendingItemWithoutItsSinkIsDone(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: true}
	svc, _ := hubService(t, hub, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass passed, want the failed delivery")
	}
	cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[:1]
	svc, _ = hubService(t, hub, cfg)
	mustPass(t, svc)
	if state := seenFile(t, cfg); len(hub.issues) != 1 || strings.Contains(state, `"pending"`) {
		t.Errorf("%d issues, state = %s, want one issue and nothing pending", len(hub.issues), state)
	}
}

// Seeding marks a half delivered item as seen for good.
func TestSeedDropsAPendingItem(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: true}
	svc, _ := hubService(t, hub, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass passed, want the failed delivery")
	}
	if err := svc.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	hub.failPushes = false
	mustPass(t, svc)
	if state := seenFile(t, cfg); len(hub.pushes) != 0 || strings.Contains(state, `"pending"`) {
		t.Errorf("%d pushes, state = %s, want none and nothing pending", len(hub.pushes), state)
	}
}

// A push that went out and could not be saved is not sent again by the same process.
func TestUnsavedDeliveryIsNotRepeated(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	hub.onPush = func() { svc.state.stateDir = file }
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass passed, want the failed save")
	}
	mustPass(t, svc)
	if len(hub.pushes) != 1 {
		t.Errorf("%d pushes, want 1", len(hub.pushes))
	}
}

func TestPendingPruning(t *testing.T) {
	state, err := LoadState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state.MarkSeen("kept")
	state.SetPending("kept", "rt", []string{"a"})
	state.SetPending("gone", "rt", []string{"a"})
	if err = state.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(state.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Pending("kept", "rt"); !slices.Equal(got, []string{"a"}) || len(loaded.pending) != 1 {
		t.Errorf("pending = %v, want only kept", loaded.pending)
	}
	if got := loaded.Pending("kept", "other"); got != nil {
		t.Errorf("pending of another route = %v, want none", got)
	}
}
