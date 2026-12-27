package releasewatch

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

// fillSeen marks n releases as seen, one second apart from the Unix epoch on: hf:x/00000 is
// the oldest.
func fillSeen(state *State, n int) {
	for i := 0; i < n; i++ {
		state.seen[fmt.Sprintf("hf:x/%05d", i)] = time.Unix(int64(i), 0).UTC().Format(time.RFC3339)
	}
}

// A release that a sink still waits for is not dropped from a full seen-set: the next ones by
// age go instead, and the sink gets it later without a second message to the other one.
func TestFullSeenSetKeepsAnOpenDelivery(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "a", "b")
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, map[string]bool{"/b": true})
	mustFailPass(t, svc)

	fillSeen(svc.state, MaxSeenRecords+1)
	svc.state.seen["hf:a/m"] = "unreadable, so the oldest"
	svc.state.seen["hf:x/00005"] = "unreadable too"
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}
	if n := svc.state.Count(); n != MaxSeenRecords || svc.state.Has("hf:x/00000") || svc.state.Has("hf:x/00005") || !svc.state.Has("hf:x/00001") {
		t.Errorf("%d seen, want %d with the two oldest delivered ones dropped", n, MaxSeenRecords)
	}
	svc, _ = hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if want := map[string]int{"/b": 1}; !maps.Equal(tries, want) {
		t.Errorf("deliveries = %v, want %v", tries, want)
	}
}

// Open deliveries have a bound of their own. A pass that ends above it gives up the oldest,
// names each in the log with its sink, and keeps the release seen.
func TestOldestOpenDeliveriesAreGivenUpInTheLog(t *testing.T) {
	cfg, log := passWithOpenDeliveries(t, MaxPendingRecords+2)
	if n := strings.Count(log, "gave up the open delivery of "); n != 2 {
		t.Errorf("%d lines, want 2", n)
	}
	for _, id := range []string{"hf:x/00000", "hf:x/00001"} {
		if line := "gave up the open delivery of " + id + " to ntfy:k: route rt: more than 1000 "; !strings.Contains(log, line) {
			t.Errorf("log lacks %q:\n%s", line, log)
		}
	}
	loaded, err := LoadState(cfg.ReleaseWatch.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.pending) != MaxPendingRecords || len(loaded.Pending("hf:x/00001", "rt").Sinks) != 0 || !loaded.Has("hf:x/00001") {
		t.Errorf("file holds %d open deliveries, want %d and the given up release still seen", len(loaded.pending), MaxPendingRecords)
	}
}

func TestOpenDeliveriesUpToTheBoundStay(t *testing.T) {
	if _, log := passWithOpenDeliveries(t, MaxPendingRecords); strings.Contains(log, "gave up") {
		t.Errorf("log = %s, want nothing given up", log)
	}
}

// passWithOpenDeliveries makes one pass that lists nothing over n releases with an open
// delivery and returns its configuration and log.
func passWithOpenDeliveries(t *testing.T, n int) (config.Config, string) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	svc, stdout := hubService(t, &fakeHub{models: "[]"}, cfg)
	fillSeen(svc.state, n+1)
	for i := 0; i < n; i++ {
		svc.state.SetPending(fmt.Sprintf("hf:x/%05d", i), "rt", pendingDelivery{Sinks: []string{"ntfy:k"}})
	}
	mustPass(t, svc)
	return cfg, stdout.String()
}

// Seeding ends the open deliveries of a release on every route, also when only another route
// than the one that lists it has one.
func TestSeedEndsOpenDeliveriesOfEveryRoute(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "a", "b")
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, map[string]bool{"/b": true})
	mustFailPass(t, svc)

	seeding := cfg
	other := cfg.ReleaseWatch.Routes[0]
	other.Name = "other"
	seeding.ReleaseWatch.Routes = []config.ReleaseWatchRoute{other}
	svc, log := hubService(t, hub, seeding)
	// Use the same ntfy server so the destinations stay configured.
	topicServer(t, hub, svc, nil)
	missed := svc.state.Pending("hf:a/m", cfg.ReleaseWatch.Routes[0].Name).Sinks
	if len(missed) != 1 {
		t.Fatalf("open sinks = %v, want the one that failed", missed)
	}
	if err := svc.Seed(t.Context()); err != nil {
		t.Fatal(err)
	}
	line := "gave up the open delivery of hf:a/m to " + missed[0] + ": route " + cfg.ReleaseWatch.Routes[0].Name + ": seeded\n"
	if strings.Count(log.String(), line) != 1 {
		t.Errorf("log = %s, want one line %q", log, line)
	}
	svc, _ = hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if len(tries) != 0 {
		t.Errorf("deliveries = %v, want none after the seed", tries)
	}
	checkSeenFile(t, cfg, []string{`"version": 3`}, []string{`"pending"`})
}

// Two sinks of one repository that differ in their label can change places while one of them
// is open: the retry still searches and files under the label of the one that failed.
func TestSwappedSinksKeepTheirOpenDelivery(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	sink := func(label string) config.ReleaseWatchSink {
		return config.ReleaseWatchSink{GitHubIssue: &config.GitHubIssueSink{Repo: "owner/consumer", Labels: []string{label}}}
	}
	route := &cfg.ReleaseWatch.Routes[0]
	route.Sinks = []config.ReleaseWatchSink{sink("first"), sink("second")}
	svc, _ := hubService(t, hub, cfg)
	keys := sinkKeys(openSinks(svc.client.sinkServers(), route.Sinks, nil))
	svc.state.MarkSeen("hf:a/m")
	svc.state.SetPending("hf:a/m", route.Name, pendingDelivery{Sinks: keys[1:], Filtered: true})
	route.Sinks[0], route.Sinks[1] = route.Sinks[1], route.Sinks[0]
	mustPass(t, svc)
	if len(hub.issues) != 1 || len(hub.issues[0].Labels) != 1 || hub.issues[0].Labels[0] != "second" {
		t.Errorf("issues = %+v, want one with the label of the open sink", hub.issues)
	}
}

// A sink whose labels change while it is open is recorded under its new settings, so it is
// still found once a second sink of that repository joins the route.
func TestChangedSinkIsRecordedAnew(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failIssues: true}
	svc, _ := hubService(t, hub, cfg)
	mustFailPass(t, svc)

	route := &cfg.ReleaseWatch.Routes[0]
	route.Sinks[0].GitHubIssue.Labels = []string{"new"}
	svc, _ = hubService(t, hub, cfg)
	mustFailPass(t, svc)
	joined := config.ReleaseWatchSink{GitHubIssue: &config.GitHubIssueSink{Repo: "owner/consumer", Labels: []string{"joined"}}}
	route.Sinks = append([]config.ReleaseWatchSink{joined}, route.Sinks...)
	hub.failIssues = false
	svc, _ = hubService(t, hub, cfg)
	mustPass(t, svc)
	if len(hub.issues) != 1 || hub.issues[0].Labels[0] != "new" {
		t.Errorf("issues = %+v, want one at the changed sink", hub.issues)
	}
}
