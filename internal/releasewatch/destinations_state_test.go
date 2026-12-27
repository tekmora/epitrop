package releasewatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

// A source that leaves the routes of an unstarted destination loses its start point there, so
// it needs a new poll when it comes back; a destination left with polled sources only starts.
func TestTrimUnstartedSources(t *testing.T) {
	waiting := destinationState{Sources: []string{"github:o/gone", "github:o/kept"}}
	next, changed := trimUnstartedSources(waiting, []string{"github:o/kept", "github:o/new"})
	if !changed || next.Started || !slices.Equal(next.Sources, []string{"github:o/kept"}) {
		t.Errorf("trimUnstartedSources = %+v, %t, want only o/kept and a change", next, changed)
	}
	next, changed = trimUnstartedSources(waiting, []string{"github:o/kept"})
	if !changed || !next.Started || len(next.Sources) != 0 {
		t.Errorf("trimUnstartedSources = %+v, %t, want a started destination", next, changed)
	}
}

// A seed is a complete poll of its source for every destination the source reaches: it starts
// a waiting destination once all its sources are seeded and leaves other destinations waiting.
func TestSeededSourceStartsWaitingDestination(t *testing.T) {
	state := newState(t.TempDir())
	state.destinations = map[string]destinationState{"both": {}, "other": {}}
	byTarget := map[string][]string{"both": {"github:o/a", "github:o/b"}, "other": {"github:o/c"}}

	state.recordSeededSource("github:o/a", []ReleaseItem{{ID: "a1"}}, byTarget)
	if got := state.destinations["both"]; got.Started || !slices.Equal(got.Sources, []string{"github:o/a"}) {
		t.Errorf("after the first source = %+v, want waiting with o/a recorded", got)
	}
	state.recordSeededSource("github:o/b", nil, byTarget)
	if got := state.destinations["both"]; !got.Started {
		t.Errorf("after both sources = %+v, want started", got)
	}
	if got := state.destinations["other"]; got.Started || len(got.Sources) != 0 {
		t.Errorf("destination without the seeded sources = %+v, want still waiting", got)
	}
	if !state.Has("a1") {
		t.Error("the seeded release is not recorded as seen")
	}
}

// Two routes to one destination add up: it waits for the sources of both, and its start point
// is in the file before the pass goes on, so a crash after it cannot lose the start.
func TestStartPointCoversEveryRouteAndIsSaved(t *testing.T) {
	first, second := config.ReleaseWatchSource{GitHub: "o/a"}, config.ReleaseWatchSource{GitHub: "o/b"}
	cfg := twoTopicRoutesConfig(t, first, false)
	routes := cfg.ReleaseWatch.Routes
	routes[1].Sources = []config.ReleaseWatchSource{second}
	routes[1].Sinks = routes[0].Sinks
	svc, _ := hubService(t, &fakeHub{}, cfg)
	target := svc.routeTargets(routes[0])[0]
	if got, want := svc.destinationSources()[target], []string{"github:o/a", "github:o/b"}; !slices.Equal(got, want) {
		t.Fatalf("sources of the shared destination = %v, want %v", got, want)
	}

	svc.state.destinations = map[string]destinationState{target: {}}
	if err := svc.startDestinations(routes[0], first, []ReleaseItem{{ID: "a1"}}); err != nil {
		t.Fatal(err)
	}
	saved, err := LoadState(cfg.ReleaseWatch.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := saved.destinations[target]; got.Started || !slices.Equal(got.Sources, []string{"github:o/a"}) {
		t.Errorf("saved destination = %+v, want waiting for o/b with o/a recorded", got)
	}
	if !saved.Has("a1") || !slices.Contains(saved.DeliveredTargets("a1"), target) {
		t.Error("the start point is not in the saved file")
	}
}

// A start point that cannot be saved fails the pass and delivers nothing from that source, also
// when a later save works: the operator must learn that the source was not handled.
func TestUnsavedStartPointFailsThePass(t *testing.T) {
	src := rerankSource()
	source := config.ReleaseWatchSource{HuggingFace: &src}
	cfg := twoTopicRoutesConfig(t, source, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, log := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	route := cfg.ReleaseWatch.Routes[0]
	svc.state.destinations = map[string]destinationState{svc.routeTargets(route)[0]: {}}
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	svc.state.stateDir = blocked

	var tally passTally
	if err := svc.processSource(context.Background(), route, source, &tally, 12); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tally.failed, []string{"seen-set"}) || len(tries) != 0 {
		t.Errorf("failed = %v, deliveries = %v, want the seen-set failure and no delivery", tally.failed, tries)
	}
	if !svc.state.Unsaved() {
		t.Errorf("state counts as saved after a failed save; log: %s", log)
	}
}

// Removing one of two sources from an unstarted destination starts it at once when the remaining
// source was already recorded, or drops the removed source's key and keeps waiting when the
// removed source was the recorded one until the remaining source completes its poll.
func TestWaitingDestinationDropsRemovedSource(t *testing.T) {
	t.Run("already_recorded_source_starts_destination", checkRecordedSourceStartsWhenOtherLeaves)
	t.Run("removed_recorded_source_clears_key_and_waits", checkRemovedRecordedSourceClearsKeyAndWaits)
}

func setupWaitingTwoSourceDestination(t *testing.T, ghURL string) (config.Config, *fakeHub) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "known-topic")
	hub := &fakeHub{models: "[" + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, nil)
	mustPass(t, svc)

	cfg.ReleaseWatch.Routes[0].Sources = append(cfg.ReleaseWatch.Routes[0].Sources, config.ReleaseWatchSource{GitHub: "o/pending"})
	pushSinks(cfg, "known-topic", "waiting-topic")
	svc, _ = hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, ghURL)
	topicServer(t, hub, svc, nil)
	mustFailPass(t, svc)
	checkSeenFile(t, cfg, []string{`"started": false`, `"sources"`}, nil)
	return cfg, hub
}

func checkRecordedSourceStartsWhenOtherLeaves(t *testing.T) {
	failGH := true
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failGH {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		testWrite(w, `[{"tag_name":"v1.0.0"}]`)
	}))
	t.Cleanup(gh.Close)

	cfg, hub := setupWaitingTwoSourceDestination(t, gh.URL)
	// Remove the unrecorded failing GitHub source: the recorded HF poll alone now covers want.
	cfg.ReleaseWatch.Routes[0].Sources = cfg.ReleaseWatch.Routes[0].Sources[:1]
	svc, stdout := hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/waiting-topic"] != 0 || strings.Contains(stdout.String(), "starts now:") {
		t.Fatalf("after unrecorded source left: tries = %v, log = %s, want 0 and no start line", tries, stdout)
	}
	checkSeenFile(t, cfg, []string{`"started": true`}, []string{`"started": false`, `"sources"`})

	// Because waiting-topic is now started, adding a working source delivers instead of seeding.
	failGH = false
	cfg.ReleaseWatch.Routes[0].Sources = append(cfg.ReleaseWatch.Routes[0].Sources, config.ReleaseWatchSource{GitHub: "o/added"})
	svc, stdout = hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	tries = topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/waiting-topic"] != 1 || strings.Contains(stdout.String(), "starts now:") {
		t.Fatalf("added source after start: tries = %v, log = %s, want 1 delivery and no start line", tries, stdout)
	}
}

func checkRemovedRecordedSourceClearsKeyAndWaits(t *testing.T) {
	failGH := true
	releases := `[{"tag_name":"v1.0.0"}]`
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failGH {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		testWrite(w, releases)
	}))
	t.Cleanup(gh.Close)

	cfg, hub := setupWaitingTwoSourceDestination(t, gh.URL)
	// Remove the recorded HF source while GitHub still fails: the HF key leaves and the destination waits.
	cfg.ReleaseWatch.Routes[0].Sources = cfg.ReleaseWatch.Routes[0].Sources[1:]
	svc, _ := hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	topicServer(t, hub, svc, nil)
	mustFailPass(t, svc)
	checkSeenFile(t, cfg, []string{`"started": false`}, []string{`"sources"`, "text-ranking"})

	// Once the remaining GitHub source completes a poll, it sets the start point and starts the destination.
	failGH = false
	svc, stdout := hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/waiting-topic"] != 0 || strings.Count(stdout.String(), "starts now: 1 releases of github:o/pending") != 1 {
		t.Fatalf("remaining source recovery: tries = %v, log = %s, want 0 tries and 1 start line", tries, stdout)
	}
	checkSeenFile(t, cfg, []string{`"started": true`}, []string{`"started": false`, `"sources"`})

	releases = `[{"tag_name":"v2.0.0"},{"tag_name":"v1.0.0"}]`
	tries = topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/waiting-topic"] != 1 {
		t.Fatalf("next release after start: tries = %v, want 1", tries)
	}
}
