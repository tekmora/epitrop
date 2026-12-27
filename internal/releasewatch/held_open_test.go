package releasewatch

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

func initStartedAndHeldRoute(t *testing.T, h *multiHFStandIn, srcA, srcB config.ReleaseWatchSource, reverseSinks bool) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-1"}}},
		}},
	}
	h.models["a"] = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	sinks := []config.ReleaseWatchSink{
		{Ntfy: &config.NtfySink{Topic: "topic-1"}},
		{Ntfy: &config.NtfySink{Topic: "topic-d"}},
	}
	if reverseSinks {
		slices.Reverse(sinks)
	}
	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{srcA, srcB}
	cfg.ReleaseWatch.Routes[0].Sinks = sinks
	h.status["b"] = http.StatusServiceUnavailable
	svc, _ = h.service(t, cfg)
	mustFailPass(t, svc)

	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{srcB, srcA}
	h.status["b"] = 0
	clear(h.tries)
	h.pushed = make(map[string][]string)
	h.priorities = nil
	return cfg
}

// While an open delivery to a down sink stays on the route, a destination whose held start
// point owes the release through a later source gets it once in that pass across reloads.
func TestHeldDestinationDeliversBesideDownSink(t *testing.T) {
	for _, reverseSinks := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse_sinks_%t", reverseSinks), func(t *testing.T) {
			checkHeldBesideDownSink(t, reverseSinks)
		})
	}
}

func checkHeldBesideDownSink(t *testing.T, reverseSinks bool) {
	t.Helper()
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := initStartedAndHeldRoute(t, h, srcA, srcB, reverseSinks)
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-1"] = true

	for pass := 1; pass <= 3; pass++ {
		svc, _ := h.service(t, cfg)
		mustFailPass(t, svc)
		assertPushCounts(t, h, fmt.Sprintf("pass %d while topic-1 down", pass), 0, 1)
	}
	checkSeenFile(t, cfg, []string{`"pending"`}, []string{`"held"`})

	h.downSinks["/topic-1"] = false
	recovered, _ := h.service(t, cfg)
	mustPass(t, recovered)
	assertPushCounts(t, h, "after topic-1 recovery", 1, 1)
	checkSeenFile(t, cfg, nil, []string{`"pending"`, `"held"`})

	again, _ := h.service(t, cfg)
	mustPass(t, again)
	assertPushCounts(t, h, "extra pass", 1, 1)
}

func assertPushCounts(t *testing.T, h *multiHFStandIn, stage string, wantTopic1, wantTopicD int) {
	t.Helper()
	if len(h.pushed["/topic-1"]) != wantTopic1 || len(h.pushed["/topic-d"]) != wantTopicD {
		t.Fatalf("%s: topic-1=%d topic-d=%d, want %d and %d",
			stage, len(h.pushed["/topic-1"]), len(h.pushed["/topic-d"]), wantTopic1, wantTopicD)
	}
}

// An unfiltered source delivers a release held for it even when the route's open delivery is
// filtered, leaving the open delivery's sink and Filtered flag intact.
func TestHeldDestinationDeliversThroughUnfilteredSourceBesideFilteredPending(t *testing.T) {
	h := newMultiHFStandIn(t)
	_, srcB, _ := threeSharedSources()
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	cfg := initStartedAndHeldRoute(t, h, unfilteredA, srcB, false)
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-1"] = true

	svc, _ := h.service(t, cfg)
	topic1Key := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[0].key
	mustFailPass(t, svc)
	assertPushCounts(t, h, "after unfiltered A pass", 0, 1)
	assertPendingFilteredSink(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", topic1Key)
	checkSeenFile(t, cfg, []string{`"filtered": true`}, []string{`"held"`})

	h.downSinks["/topic-1"] = false
	h.models["b"] = "[]"
	reloaded, _ := h.service(t, cfg)
	mustPass(t, reloaded)
	assertPushCounts(t, h, "unfiltered-only pass with topic-1 up", 0, 1)
	assertPendingFilteredSink(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", topic1Key)
}

func assertPendingFilteredSink(t *testing.T, stateDir, id, route, wantSink string) {
	t.Helper()
	loaded, err := LoadState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	got := loaded.Pending(id, route)
	if !got.Filtered || !slices.Equal(got.Sinks, []string{wantSink}) {
		t.Fatalf("pending(%s, %s) = %+v, want [%s] with Filtered=true", id, route, got, wantSink)
	}
}

// When the held destination is down as well, its held entry stays as the retry record without
// entering the open delivery, keeps the source due, and delivers once on the next pass.
func TestHeldDestinationDownKeepsHeldAndLeavesOpenDeliveryUnchanged(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	srcA.HuggingFace.IntervalHours = 24
	cfg := initStartedAndHeldRoute(t, h, srcA, srcB, false)
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-1"] = true
	h.downSinks["/topic-d"] = true

	svc, _ := h.service(t, cfg)
	sinks := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)
	topic1Key, topicDTarget := sinks[0].key, sinks[1].target
	clear(svc.state.polled)
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}
	svc, _ = h.service(t, cfg)
	mustFailPass(t, svc)
	if h.tries["/topic-d"] != 1 {
		t.Fatalf("tries to down topic-d = %d, want 1", h.tries["/topic-d"])
	}
	assertPendingFilteredSink(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", topic1Key)
	loaded, err := LoadState(cfg.ReleaseWatch.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(loaded.held["hf:a/r"][topicDTarget], []string{sourceKey(srcA)}) {
		t.Fatalf("held after down pass = %+v, want [%s]", loaded.held, sourceKey(srcA))
	}
	checkSeenFile(t, cfg, []string{`"held"`}, []string{`"polled"`})

	h.downSinks["/topic-d"] = false
	reloaded, _ := h.service(t, cfg)
	mustFailPass(t, reloaded)
	assertPushCounts(t, h, "next pass with topic-d up", 0, 1)

	h.downSinks["/topic-1"] = false
	done, _ := h.service(t, cfg)
	mustPass(t, done)
	mustPass(t, done)
	assertPushCounts(t, h, "after topic-1 also up", 1, 1)
}

// While a held destination stays down across many releases, failed held tries are bounded by
// sinkFailures without spending room under per_source_cap, and new releases of the same source
// still get their full room.
func TestHeldDestinationDownLeavesPerSourceCapForNewReleases(t *testing.T) {
	for _, topic1Down := range []bool{false, true} {
		t.Run(fmt.Sprintf("topic_1_down_first_%t", topic1Down), func(t *testing.T) {
			checkHeldDownPerSourceCap(t, topic1Down)
		})
	}
}

func checkHeldDownPerSourceCap(t *testing.T, topic1Down bool) {
	t.Helper()
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := initStartedAndHeldRoute(t, h, srcA, srcB, false)
	cfg.ReleaseWatch.PerSourceCap = 2
	heldModels := make([]string, 0, 4)
	for i := 4; i >= 1; i-- {
		heldModels = append(heldModels, model(fmt.Sprintf("a/%d", i), "text-ranking", 1, apache))
	}
	h.models["b"] = "[" + strings.Join(heldModels, ",") + "]"
	h.models["a"] = "[" + strings.Join(append(slices.Clone(heldModels), model("a/0", "text-ranking", 1, apache)), ",") + "]"
	h.downSinks["/topic-1"] = topic1Down
	h.downSinks["/topic-d"] = true

	for pass := 0; pass < 2; pass++ {
		svc, _ := h.service(t, cfg)
		mustFailPass(t, svc)
	}
	clear(h.tries)
	bounded, _ := h.service(t, cfg)
	mustFailPass(t, bounded)
	if h.tries["/topic-d"] != 2 {
		t.Fatalf("failed held tries on one pass = %d, want per_source_cap of 2", h.tries["/topic-d"])
	}

	h.downSinks["/topic-1"] = false
	h.models["b"] = "[]"
	h.pushed["/topic-1"] = nil
	fresh := []string{model("a/6", "text-ranking", 1, apache), model("a/5", "text-ranking", 1, apache)}
	h.models["a"] = "[" + strings.Join(append(fresh, heldModels...), ",") + "]"
	next, _ := h.service(t, cfg)
	mustFailPass(t, next)
	if len(h.pushed["/topic-1"]) != 2 || !strings.Contains(h.pushed["/topic-1"][0], "a/5") || !strings.Contains(h.pushed["/topic-1"][1], "a/6") {
		t.Fatalf("new releases delivered to topic-1 = %v, want [a/5, a/6]", h.pushed["/topic-1"])
	}
}

// A sink added to a route after an open delivery receives the release once when its destination
// was already started without a delivered or held entry for it, whereas a new destination whose
// first complete poll still lists the release records it at that start point without filing.
func TestSinkAddedAfterOpenDeliveryGetsReleaseOnlyWithoutStartPoint(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, srcC := threeSharedSources()
	cfg := initStartedAndHeldRoute(t, h, srcA, srcB, false)
	cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, config.ReleaseWatchRoute{
		Name:    "keep-extra",
		Sources: []config.ReleaseWatchSource{srcC},
		Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-extra"}}},
	})
	h.models["c"] = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	h.status["b"] = http.StatusServiceUnavailable
	svc, _ := h.service(t, cfg)
	mustFailPass(t, svc)

	rel := model("a/r", "text-ranking", 1, apache)
	h.status["b"] = 0
	h.models["b"] = "[" + rel + "]"
	h.downSinks["/topic-1"] = true
	h.status["a"] = http.StatusServiceUnavailable
	svc, _ = h.service(t, cfg)
	mustFailPass(t, svc)

	cfg.ReleaseWatch.Routes[0].Sinks = append(cfg.ReleaseWatch.Routes[0].Sinks,
		config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-extra"}},
		config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-new"}},
	)
	h.status["a"] = 0
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	clear(h.tries)
	reloaded, _ := h.service(t, cfg)
	mustFailPass(t, reloaded)
	assertPushCounts(t, h, "while topic-1 down", 0, 1)
	if len(h.pushed["/topic-extra"]) != 1 || h.tries["/topic-new"] != 0 {
		t.Fatalf("added sinks while topic-1 down = extra:%d new:%d, want 1 and 0", len(h.pushed["/topic-extra"]), h.tries["/topic-new"])
	}

	h.downSinks["/topic-1"] = false
	h.models["b"] = "[]"
	clear(h.tries)
	done, _ := h.service(t, cfg)
	mustPass(t, done)
	assertPushCounts(t, h, "after topic-1 recovery", 1, 1)
	if h.tries["/topic-extra"] != 0 || h.tries["/topic-new"] != 0 {
		t.Fatalf("tries to added sinks on recovery pass = extra:%d new:%d, want 0 and 0", h.tries["/topic-extra"], h.tries["/topic-new"])
	}
}

// An unfiltered source trying a held destination does not drop or rewrite the route's filtered
// open delivery when that open delivery's sink left the route; the filtered source drops it.
func TestUnfilteredHeldPassLeavesRemovedFilteredPendingSinkForFilteredSource(t *testing.T) {
	h := newMultiHFStandIn(t)
	_, srcB, srcC := threeSharedSources()
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	cfg := initStartedAndHeldRoute(t, h, unfilteredA, srcB, false)
	cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, config.ReleaseWatchRoute{
		Name:    "keep-topic-1",
		Sources: []config.ReleaseWatchSource{srcC},
		Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-1"}}},
	})
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.downSinks["/topic-1"] = true
	svc, _ := h.service(t, cfg)
	topic1Key := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[0].key
	mustFailPass(t, svc)

	// Remove topic-1 from rt (still configured on keep-topic-1); let only unfiltered A poll R.
	cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[1:]
	h.models["b"] = "[]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	unfilteredSvc, unfilteredLog := h.service(t, cfg)
	mustPass(t, unfilteredSvc)
	assertPushCounts(t, h, "unfiltered A delivers held topic-d", 0, 1)
	if strings.Contains(unfilteredLog.String(), "dropped the open delivery") {
		t.Fatalf("unfiltered pass dropped filtered pending: %s", unfilteredLog)
	}
	assertPendingFilteredSink(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", topic1Key)

	h.models["b"] = "[" + rel + "]"
	filteredSvc, filteredLog := h.service(t, cfg)
	mustPass(t, filteredSvc)
	wantDrop := fmt.Sprintf("release-watch: dropped the open delivery of hf:a/r to %s: route rt no longer has that sink\n", topic1Key)
	if strings.Count(filteredLog.String(), wantDrop) != 1 {
		t.Fatalf("filtered pass log = %s, want one %q", filteredLog, wantDrop)
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

// When an already-seen item fails at sink 1, succeeds and saves at sink 2, and fails at sink 3
// after state_dir breaks, commit cleared dirty so no redundant save marks the state unsaved.
func TestMiddleSinkSaveClearsDirtyPending(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, _, _ := threeSharedSources()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{
			{
				Name:    "route-seen",
				Sources: []config.ReleaseWatchSource{srcA},
				Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-0"}}},
			},
			{
				Name:    "route-three",
				Sources: []config.ReleaseWatchSource{srcA},
				Sinks: []config.ReleaseWatchSink{
					{Ntfy: &config.NtfySink{Topic: "topic-1"}},
					{Ntfy: &config.NtfySink{Topic: "topic-2"}},
					{Ntfy: &config.NtfySink{Topic: "topic-3"}},
				},
			},
		},
	}
	h.models["a"] = "[" + model("a/m", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-1"] = true
	h.downSinks["/topic-3"] = true

	svc, _ := h.service(t, cfg)
	broken := unwritableDir(t)
	h.onPost = func(path, _ string) {
		if path == "/topic-3" {
			svc.state.mu.Lock()
			svc.state.stateDir = broken
			svc.state.mu.Unlock()
		}
	}
	err := svc.RunPass(t.Context())
	if err == nil || strings.Contains(err.Error(), "seen-set") || svc.state.Unsaved() {
		t.Fatalf("RunPass = %v, unsaved = %t, want delivery failure only and saved state", err, svc.state.Unsaved())
	}
}

// When an alone held sink succeeds before an unheld sink fails on a route without an existing
// open delivery, the unheld sink's new filtered open delivery is still saved to disk.
func TestAloneHeldSinkBeforeFailingUnheldSinkSavesPending(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "route-main",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-1"}}},
		}},
	}
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	cfg.ReleaseWatch.Routes = []config.ReleaseWatchRoute{
		{
			Name:    "route-hold",
			Sources: []config.ReleaseWatchSource{srcB},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-d"}}},
		},
		{
			Name:    "route-main",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks: []config.ReleaseWatchSink{
				{Ntfy: &config.NtfySink{Topic: "topic-d"}},
				{Ntfy: &config.NtfySink{Topic: "topic-1"}},
			},
		},
	}
	h.status["b"] = http.StatusServiceUnavailable
	svc, _ = h.service(t, cfg)
	mustFailPass(t, svc)

	rel := model("a/r", "text-ranking", 1, apache)
	h.status["b"] = 0
	h.models["b"] = "[" + rel + "]"
	svc, _ = h.service(t, cfg)
	mustPass(t, svc)

	h.models["b"] = "[]"
	h.models["a"] = "[" + rel + "]"
	h.downSinks["/topic-1"] = true
	svc, _ = h.service(t, cfg)
	topic1Key := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[1].Sinks, nil)[1].key
	mustFailPass(t, svc)
	assertPendingFilteredSink(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "route-main", topic1Key)

	// Reload with only unfiltered org source listing a/r and topic-1 up: filtered pending blocks it.
	cfg.ReleaseWatch.Routes[1].Sources = []config.ReleaseWatchSource{{HuggingFaceOrg: "a"}}
	h.downSinks["/topic-1"] = false
	reloaded, _ := h.service(t, cfg)
	mustPass(t, reloaded)
	assertPushCounts(t, h, "unfiltered blocked by saved filtered pending", 0, 1)
}
