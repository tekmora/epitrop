package releasewatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

// Recording a start point or seeding over a full seen-set refreshes every listed id so pruning
// drops unlisted ids instead of filing an old listed release to the new or seeded destination.
func TestStartPointAndSeedRefreshFullSeenSet(t *testing.T) {
	t.Run("start_point", checkStartPointRefreshesFullSeenSet)
	t.Run("seed", checkSeedRefreshesFullSeenSet)
}

func fullSeenSetWithListedOldest(t *testing.T, oldModel string) (config.Config, *fakeHub) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "known-topic")
	hub := &fakeHub{models: "[" + model(oldModel, "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, nil)
	mustPass(t, svc)

	fillSeen(svc.state, MaxSeenRecords-1)
	svc.state.seen["hf:"+oldModel] = "1969-12-31T23:59:59Z"
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}
	if got := svc.state.Count(); got != MaxSeenRecords {
		t.Fatalf("seen count before poll = %d, want %d", got, MaxSeenRecords)
	}
	return cfg, hub
}

func checkStartPointRefreshesFullSeenSet(t *testing.T) {
	cfg, hub := fullSeenSetWithListedOldest(t, "a/quiet")
	pushSinks(cfg, "known-topic", "new-topic")
	hub.models = "[" + model("a/fresh", "text-ranking", 1, apache) + "," + model("a/quiet", "text-ranking", 1, apache) + "]"

	svc, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/new-topic"] != 0 || tries["/known-topic"] != 1 {
		t.Fatalf("tries = %v, want 0 to new-topic and 1 to known-topic", tries)
	}
	loaded, err := LoadState(cfg.ReleaseWatch.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Count() != MaxSeenRecords || !loaded.Has("hf:a/quiet") || loaded.Has("hf:x/00000") {
		t.Fatalf("after start save: count=%d quiet=%t x00000=%t, want %d, true, false",
			loaded.Count(), loaded.Has("hf:a/quiet"), loaded.Has("hf:x/00000"), MaxSeenRecords)
	}
}

func checkSeedRefreshesFullSeenSet(t *testing.T) {
	cfg, hub := fullSeenSetWithListedOldest(t, "a/quiet")
	hub.models = "[" + model("a/fresh", "text-ranking", 1, apache) + "," + model("a/quiet", "text-ranking", 1, apache) + "]"

	seeder, _ := hubService(t, hub, cfg)
	topicServer(t, hub, seeder, nil)
	if err := seeder.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(cfg.ReleaseWatch.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Count() != MaxSeenRecords || !loaded.Has("hf:a/quiet") || loaded.Has("hf:x/00000") {
		t.Fatalf("after seed save: count=%d quiet=%t x00000=%t, want %d, true, false",
			loaded.Count(), loaded.Has("hf:a/quiet"), loaded.Has("hf:x/00000"), MaxSeenRecords)
	}

	after, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, after, nil)
	mustPass(t, after)
	if len(tries) != 0 {
		t.Fatalf("deliveries after seed = %v, want none", tries)
	}
}

// Removing every route clears and saves destinations on version 3, upgrades version 1/2 with a
// backup copy, and leaves missing files and empty state_dir untouched.
func TestPassWithoutRoutesClearsDestinations(t *testing.T) {
	t.Run("version_3_forgets_destinations", checkPassWithoutRoutesForgetsVersionThree)
	t.Run("older_upgraded_and_missing_untouched", checkPassWithoutRoutesOlderAndMissing)
}

func checkPassWithoutRoutesForgetsVersionThree(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-a")
	hub := &fakeHub{models: "[" + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/topic-a"] != 1 {
		t.Fatalf("initial deliveries = %v, want 1", tries)
	}

	noRoutes := cfg
	noRoutes.ReleaseWatch.Routes = nil
	idle, _ := hubService(t, hub, noRoutes)
	topicServer(t, hub, idle, nil)
	mustPass(t, idle)
	checkSeenFile(t, cfg, []string{`"version": 3`, "hf:a/1"}, []string{`"destinations"`})

	hub.models = "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]"
	restarted, stdout := hubService(t, hub, cfg)
	tries = topicServer(t, hub, restarted, nil)
	mustPass(t, restarted)
	wantStart := "starts now: 2 releases of hf:text-ranking recorded as seen, nothing filed\n"
	if len(tries) != 0 || !strings.Contains(stdout.String(), wantStart) {
		t.Fatalf("after route returns: tries = %v, log = %s, want no deliveries and %q", tries, stdout, wantStart)
	}
}

func checkPassWithoutRoutesOlderAndMissing(t *testing.T) {
	for _, ver := range []int{1, 2} {
		raw := []byte(fmt.Sprintf("{\n  \"version\": %d,\n  \"seen\": {\n    \"hf:a/old\": \"2026-10-16T00:00:00Z\"\n  }\n}\n", ver))
		dir := writeSeenFile(t, string(raw))
		runNoRoutesPass(t, dir)
		if got := readStateFileBytes(t, dir, fmt.Sprintf("%s.v%d", SeenFileName, ver)); !bytes.Equal(got, raw) {
			t.Fatalf("version %d backup after no-routes pass = %q, want %q", ver, got, raw)
		}
		saved := string(readStateFileBytes(t, dir, SeenFileName))
		if !strings.Contains(saved, `"version": 3`) || !strings.Contains(saved, `"hf:a/old"`) || strings.Contains(saved, `"destinations"`) {
			t.Fatalf("version %d upgraded file = %s, want version 3 with seen kept and no destinations", ver, saved)
		}
	}
	emptyDir := t.TempDir()
	runNoRoutesPass(t, emptyDir)
	if _, err := os.Stat(filepath.Join(emptyDir, SeenFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat(seen-set in empty dir) = %v, want no file written", err)
	}
	runNoRoutesPass(t, "")
}

func runNoRoutesPass(t *testing.T, stateDir string) {
	t.Helper()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{StateDir: stateDir}
	svc, err := NewService(cfg, ClientOptions{Stdout: &bytes.Buffer{}})
	if err != nil {
		t.Fatal(err)
	}
	mustPass(t, svc)
}

// A JSON null from GitHub releases, GitHub tags or Hugging Face org models is an error (without
// falling back from null releases to tags, unlike []) and sets no start point on a new destination.
func TestNullSourceAnswerFailsAndSetsNoStartPoint(t *testing.T) {
	t.Run("readers_reject_null_and_keep_empty_release_fallback", checkSourceReadersRejectNull)
	t.Run("new_destination_waits_after_null_poll", checkNewDestinationWaitsAfterNullPoll)
}

func newNullSourceTestServer(t *testing.T, nullReleaseTagHits, emptyReleaseTagHits *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/null-rel/releases":
			testWrite(w, "null")
		case "/repos/o/null-rel/tags":
			*nullReleaseTagHits++
			testWrite(w, `[{"name":"v1.0.0"}]`)
		case "/repos/o/null-tags/releases", "/repos/o/ok-tags/releases":
			testWrite(w, "[]")
		case "/repos/o/null-tags/tags":
			testWrite(w, "null")
		case "/repos/o/ok-tags/tags":
			*emptyReleaseTagHits++
			testWrite(w, `[{"name":"v1.0.0"}]`)
		case "/api/models":
			testWrite(w, "null")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func checkSourceReadersRejectNull(t *testing.T) {
	var nullReleaseTagHits, emptyReleaseTagHits int
	srv := newNullSourceTestServer(t, &nullReleaseTagHits, &emptyReleaseTagHits)
	client, err := NewClient(ClientOptions{GitHubBase: srv.URL, HuggingFaceBase: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		src  config.ReleaseWatchSource
		want string
	}{
		{config.ReleaseWatchSource{GitHub: "o/null-rel"}, "github releases for o/null-rel: the answer is not a list"},
		{config.ReleaseWatchSource{GitHub: "o/null-tags"}, "github tags for o/null-tags: the answer is not a list"},
		{config.ReleaseWatchSource{HuggingFaceOrg: "Org"}, "huggingface models for Org: the answer is not a list"},
	} {
		if _, err = FetchSource(context.Background(), client, tc.src); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("FetchSource(%+v) = %v, want %q", tc.src, err, tc.want)
		}
	}
	if nullReleaseTagHits != 0 {
		t.Fatalf("tag requests after null releases = %d, want 0", nullReleaseTagHits)
	}
	items, err := FetchSource(context.Background(), client, config.ReleaseWatchSource{GitHub: "o/ok-tags"})
	if err != nil || emptyReleaseTagHits != 1 || len(items) != 1 || items[0].ID != "github:o/ok-tags@v1.0.0" {
		t.Fatalf("empty releases fallback: items=%+v err=%v tagHits=%d, want 1 tag item", items, err, emptyReleaseTagHits)
	}
}

func checkNewDestinationWaitsAfterNullPoll(t *testing.T) {
	server := &pollStandIn{releases: `[{"tag_name":"v1.0.0"}]`}
	run := startPollStandIn(t, server)
	cfg := testGitHubNtfyConfig(t, "o/r", 3)
	if _, err := run(cfg); err != nil || server.pushes != 1 {
		t.Fatalf("initial pass = %v, pushes = %d, want nil and 1", err, server.pushes)
	}

	server.pushes = 0
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "after-null"}}}
	server.releases = "null"
	if log, err := run(cfg); err == nil || server.pushes != 0 || strings.Contains(log, "starts now:") {
		t.Fatalf("null poll pass = %v, pushes = %d, log = %s, want error, 0 pushes and no start point", err, server.pushes, log)
	}
	checkSeenFile(t, cfg, []string{`"started": false`}, nil)
	checkStartAfterRecovery(t, server, func() (string, error) { return run(cfg) })
}

// Two sinks on one route with the same topic both send only when that route reaches the topic
// first; when another route delivers there first, neither of the two sinks sends.
func TestTwoSinksWithOneTopicBesideAnotherRoute(t *testing.T) {
	for _, aFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("route_a_first_%t", aFirst), func(t *testing.T) {
			src := rerankSource()
			cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, false)
			cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{
				{Ntfy: &config.NtfySink{Topic: "shared", Priority: 4}},
			}
			cfg.ReleaseWatch.Routes[1].Sinks = []config.ReleaseWatchSink{
				{Ntfy: &config.NtfySink{Topic: "shared", Priority: 3}},
				{Ntfy: &config.NtfySink{Topic: "shared", Priority: 5}},
			}
			want := []string{"4"}
			if !aFirst {
				slices.Reverse(cfg.ReleaseWatch.Routes)
				want = []string{"3", "5"}
			}
			var got []string
			ntfy := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = append(got, r.Header.Get("Priority"))
			}))
			t.Cleanup(ntfy.Close)
			svc, _ := hubService(t, &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}, cfg)
			svc.client.ntfyBaseURL = mustParseURL(t, ntfy.URL)
			mustPass(t, svc)
			mustPass(t, svc)
			if !slices.Equal(got, want) {
				t.Fatalf("priorities sent = %v, want %v", got, want)
			}
		})
	}
}

// A destination that leaves the configuration loses its open deliveries with a drop line, also
// when every route leaves or watch seed runs, while open deliveries to kept destinations stay.
func TestRemovedDestinationDropsOpenDeliveries(t *testing.T) {
	t.Run("sink_removed_then_returned", func(t *testing.T) {
		checkRemovedDestinationReturnsClean(t, "sink")
	})
	t.Run("route_with_destination_removed_then_returned", func(t *testing.T) {
		checkRemovedDestinationReturnsClean(t, "route")
	})
	t.Run("all_routes_removed_then_returned", func(t *testing.T) {
		checkRemovedDestinationReturnsClean(t, "all")
	})
	t.Run("other_target_kept_and_retried", checkRemovedDestinationKeepsOtherTarget)
	t.Run("seed_drops_removed_destinations_sorted", checkSeedDropsRemovedDestinationsSorted)
}

func checkRemovedDestinationReturnsClean(t *testing.T, mode string) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-x", "topic-y")
	if mode == "route" {
		cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, config.ReleaseWatchRoute{
			Name: "keep-x", Sources: cfg.ReleaseWatch.Routes[0].Sources,
			Sinks: []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-x"}}},
		})
	}
	listed := "[" + model("a/1", "text-ranking", 1, apache) + "]"
	hub := &fakeHub{models: listed}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/topic-y": true}
	topicServer(t, hub, svc, down)
	ySink := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[1]
	mustFailPass(t, svc)

	removed := removedDestinationConfig(cfg, mode)
	if mode == "sink" {
		hub.models = "[]"
	}
	mid, midLog := hubService(t, hub, removed)
	topicServer(t, hub, mid, nil)
	mustPass(t, mid)
	wantDrop := fmt.Sprintf("release-watch: dropped the open delivery of hf:a/1 to %s: route rt no longer has that sink\n", ySink.key)
	if strings.Count(midLog.String(), wantDrop) != 1 {
		t.Fatalf("removal pass log = %s, want one %q", midLog, wantDrop)
	}
	checkSeenFile(t, cfg, []string{`"version": 3`, "hf:a/1"}, []string{`"pending"`, ySink.target})

	hub.models = listed
	assertReturnedDestinationGetsOnlyNew(t, hub, cfg, ySink.target)
}

func removedDestinationConfig(cfg config.Config, mode string) config.Config {
	out := cfg
	out.ReleaseWatch.Routes = slices.Clone(cfg.ReleaseWatch.Routes)
	switch mode {
	case "sink":
		pushSinks(out, "topic-x")
	case "route":
		out.ReleaseWatch.Routes = out.ReleaseWatch.Routes[1:]
	case "all":
		out.ReleaseWatch.Routes = nil
	}
	return out
}

func assertReturnedDestinationGetsOnlyNew(t *testing.T, hub *fakeHub, cfg config.Config, yTarget string) {
	t.Helper()
	restarted, startLog := hubService(t, hub, cfg)
	tries := topicServer(t, hub, restarted, nil)
	mustPass(t, restarted)
	wantStart := fmt.Sprintf("release-watch: destination %s starts now: 1 releases of hf:text-ranking recorded as seen, nothing filed\n", yTarget)
	if len(tries) != 0 || strings.Count(startLog.String(), wantStart) != 1 || strings.Contains(startLog.String(), "dropped the open delivery") {
		t.Fatalf("return pass: tries = %v, log = %s, want no deliveries, one %q and no second drop", tries, startLog, wantStart)
	}

	hub.models = "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]"
	mustPass(t, restarted)
	if want := map[string]int{"/topic-x": 1, "/topic-y": 1}; !maps.Equal(tries, want) {
		t.Fatalf("next release tries = %v, want %v", tries, want)
	}
}

func checkRemovedDestinationKeepsOtherTarget(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-w", "topic-x", "topic-z")
	listed := "[" + model("a/1", "text-ranking", 1, apache) + "]"
	hub := &fakeHub{models: listed}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, map[string]bool{"/topic-x": true, "/topic-z": true})
	sinks := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)
	xKey, zKey := sinks[1].key, sinks[2].key
	mustFailPass(t, svc)

	pushSinks(cfg, "topic-w", "topic-z")
	hub.models = "[]"
	mid, midLog := hubService(t, hub, cfg)
	topicServer(t, hub, mid, map[string]bool{"/topic-z": true})
	mustPass(t, mid)
	wantDrop := fmt.Sprintf("release-watch: dropped the open delivery of hf:a/1 to %s: route rt no longer has that sink\n", xKey)
	if strings.Count(midLog.String(), wantDrop) != 1 || strings.Contains(midLog.String(), zKey) {
		t.Fatalf("log = %s, want only %q", midLog, wantDrop)
	}
	if left := mid.state.Pending("hf:a/1", "rt"); !slices.Equal(left.Sinks, []string{zKey}) || !left.Filtered {
		t.Fatalf("pending after removing x = %+v, want [%s] with Filtered=true", left, zKey)
	}

	pushSinks(cfg, "topic-w", "topic-x", "topic-z")
	hub.models = listed
	restarted, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, restarted, nil)
	mustPass(t, restarted)
	if want := map[string]int{"/topic-z": 1}; !maps.Equal(tries, want) {
		t.Fatalf("retry tries = %v, want only z delivered %v", tries, want)
	}
	checkSeenFile(t, cfg, []string{`"version": 3`}, []string{`"pending"`})
}

func checkSeedDropsRemovedDestinationsSorted(t *testing.T) {
	src := rerankSource()
	cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, true)
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{
		{Ntfy: &config.NtfySink{Topic: "topic-x"}},
		{Ntfy: &config.NtfySink{Topic: "topic-y"}},
	}
	cfg.ReleaseWatch.Routes[1].Sinks = []config.ReleaseWatchSink{
		{Ntfy: &config.NtfySink{Topic: "topic-x"}},
		{Ntfy: &config.NtfySink{Topic: "topic-y", Priority: 5}},
		{Ntfy: &config.NtfySink{Topic: "topic-y", Priority: 3}},
	}
	hub := &fakeHub{models: "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, map[string]bool{"/topic-y": true})
	bKey := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[1].key
	aSinks := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[1].Sinks, nil)
	aKeys := []string{aSinks[1].key, aSinks[2].key}
	slices.Sort(aKeys)
	yTarget := aSinks[1].target
	mustFailPass(t, svc)

	cfg.ReleaseWatch.Routes = cfg.ReleaseWatch.Routes[1:]
	cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[:1]
	seeder, seedLog := hubService(t, hub, cfg)
	topicServer(t, hub, seeder, nil)
	if err := seeder.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantLines := []string{
		fmt.Sprintf("release-watch: dropped the open delivery of hf:a/1 to %s: route route-a no longer has that sink", aKeys[0]),
		fmt.Sprintf("release-watch: dropped the open delivery of hf:a/1 to %s: route route-a no longer has that sink", aKeys[1]),
		fmt.Sprintf("release-watch: dropped the open delivery of hf:a/1 to %s: route route-b no longer has that sink", bKey),
		fmt.Sprintf("release-watch: dropped the open delivery of hf:a/2 to %s: route route-a no longer has that sink", aKeys[0]),
		fmt.Sprintf("release-watch: dropped the open delivery of hf:a/2 to %s: route route-a no longer has that sink", aKeys[1]),
		fmt.Sprintf("release-watch: dropped the open delivery of hf:a/2 to %s: route route-b no longer has that sink", bKey),
	}
	wantPrefix := strings.Join(wantLines, "\n") + "\n"
	if !strings.HasPrefix(seedLog.String(), wantPrefix) || strings.Contains(seedLog.String(), "gave up") {
		t.Fatalf("seed log = %s, want prefix %q and no gave-up line", seedLog, wantPrefix)
	}
	if slices.Contains(seeder.state.DeliveredTargets("hf:a/1"), yTarget) {
		t.Fatalf("removed target %s added to delivered on seed", yTarget)
	}
}
