package releasewatch

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

func initTwoSinkHeldRoute(t *testing.T, h *multiHFStandIn, srcA, srcB config.ReleaseWatchSource, withTopic1, reversePrio bool) config.Config {
	t.Helper()
	cfg := config.Default()
	seedTopic := "seed-topic"
	if withTopic1 {
		seedTopic = "topic-1"
	}
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: seedTopic}}},
		}},
	}
	h.models["a"] = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	dSinks := []config.ReleaseWatchSink{
		{Ntfy: &config.NtfySink{Topic: "topic-d", Priority: 3}},
		{Ntfy: &config.NtfySink{Topic: "topic-d", Priority: 5}},
	}
	if reversePrio {
		slices.Reverse(dSinks)
	}
	sinks := dSinks
	if withTopic1 {
		sinks = append([]config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-1", Priority: 4}}}, dSinks...)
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

// On a route with two sinks of one held destination, when one priority succeeds and the other
// fails, the remaining sink is recorded in pending and receives R once after reload in both
// sink orders, and a further pass files nothing.
func TestHeldTwoSinksOneDestinationPartialFailure(t *testing.T) {
	for _, reversePrio := range []bool{false, true} {
		t.Run(fmt.Sprintf("prio_5_first_%t", reversePrio), func(t *testing.T) {
			h := newMultiHFStandIn(t)
			srcA, srcB, _ := threeSharedSources()
			cfg := initTwoSinkHeldRoute(t, h, srcA, srcB, false, reversePrio)
			rel := model("a/r", "text-ranking", 1, apache)
			h.models["b"] = "[" + rel + "]"
			h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
			h.downSinks["/topic-d@5"] = true

			svc1, _ := h.service(t, cfg)
			mustFailPass(t, svc1)
			if !slices.Equal(h.priorities, []string{"3"}) {
				t.Fatalf("pass 1 priorities = %v, want [3]", h.priorities)
			}
			checkSeenFile(t, cfg, []string{`"pending"`, `"delivered"`}, []string{`"held"`})

			h.downSinks["/topic-d@5"] = false
			svc2, _ := h.service(t, cfg)
			mustPass(t, svc2)
			if want := map[string]int{"3": 1, "5": 1}; !maps.Equal(countStrings(h.priorities), want) {
				t.Fatalf("pass 2 priorities = %v, want 3 and 5 once each", h.priorities)
			}
			checkSeenFile(t, cfg, nil, []string{`"pending"`, `"held"`})

			svc3, _ := h.service(t, cfg)
			mustPass(t, svc3)
			if want := map[string]int{"3": 1, "5": 1}; !maps.Equal(countStrings(h.priorities), want) {
				t.Fatalf("pass 3 priorities = %v, want still 3 and 5 once each", h.priorities)
			}
		})
	}
}

// Beside an existing open delivery to down topic-1, a partial held delivery to topic-d keeps
// topic-1 on record together with priority 5, and each receives R once when up.
func TestHeldTwoSinksBesideExistingOpenDelivery(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := initTwoSinkHeldRoute(t, h, srcA, srcB, true, false)
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-1"] = true
	h.downSinks["/topic-d@5"] = true

	svc1, _ := h.service(t, cfg)
	sinks := openSinks(svc1.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)
	topic1Key, prio5Key := sinks[0].key, sinks[2].key
	mustFailPass(t, svc1)
	assertPushCounts(t, h, "pass 1", 0, 1)
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topic1Key, prio5Key}, true)

	// Recover priority 5 first while topic-1 stays down: topic-1 must stay on record.
	h.downSinks["/topic-d@5"] = false
	svc2, _ := h.service(t, cfg)
	mustFailPass(t, svc2)
	assertPushCounts(t, h, "pass 2 with prio 5 up", 0, 2)
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topic1Key}, true)

	h.downSinks["/topic-1"] = false
	svc3, _ := h.service(t, cfg)
	mustPass(t, svc3)
	svc4, _ := h.service(t, cfg)
	mustPass(t, svc4)
	assertPushCounts(t, h, "after topic-1 up", 1, 2)
	if want := map[string]int{"3": 1, "4": 1, "5": 1}; !maps.Equal(countStrings(h.priorities), want) {
		t.Fatalf("priorities = %v, want 3, 4 and 5 once each", h.priorities)
	}
}

// When the existing open delivery to topic-1 is Filtered and A is an unfiltered source, a
// partial held failure on topic-d records priority 5 as open to any source while keeping
// topic-1 restricted to filtered sources: when only unfiltered A lists R after recovery,
// priority 5 gets R and topic-1 waits until filtered B lists R again. When both held priorities
// succeed on A's pass, no added sink enters pending and Filtered stays true.
func TestHeldTwoSinksUnfilteredSourceBesideFilteredOpenDelivery(t *testing.T) {
	t.Run("partial_held_failure_keeps_each_sink_rule", checkUnfilteredPartialHeldKeepsEachSinkRule)
	t.Run("complete_held_delivery_keeps_filtered_true", checkUnfilteredCompleteHeldKeepsFilteredPending)
}

func checkUnfilteredPartialHeldKeepsEachSinkRule(t *testing.T) {
	h := newMultiHFStandIn(t)
	_, srcB, _ := threeSharedSources()
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	cfg := initTwoSinkHeldRoute(t, h, unfilteredA, srcB, true, false)
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-1"] = true
	h.downSinks["/topic-d@5"] = true

	svc1, _ := h.service(t, cfg)
	sinks := openSinks(svc1.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)
	topic1Key, prio5Key := sinks[0].key, sinks[2].key
	mustFailPass(t, svc1)
	assertPushCounts(t, h, "pass 1", 0, 1)
	assertPendingMixedRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topic1Key, prio5Key}, []string{prio5Key})

	// Filtered B no longer lists R; unfiltered A finishes prio 5 only and leaves topic-1 filtered.
	h.models["b"] = "[]"
	h.downSinks["/topic-1"] = false
	h.downSinks["/topic-d@5"] = false
	svc2, _ := h.service(t, cfg)
	mustPass(t, svc2)
	svc3, _ := h.service(t, cfg)
	mustPass(t, svc3)
	assertPushCounts(t, h, "after recovery with only unfiltered A listing R", 0, 2)
	if want := map[string]int{"3": 1, "5": 1}; !maps.Equal(countStrings(h.priorities), want) {
		t.Fatalf("priorities with only A listing R = %v, want 3 and 5 once each", h.priorities)
	}
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topic1Key}, true)
	checkSeenFile(t, cfg, []string{`"filtered": true`}, []string{`"unfiltered"`})

	// Filtered B lists R again: topic-1 receives R once and pending clears.
	h.models["b"] = "[" + rel + "]"
	svc4, _ := h.service(t, cfg)
	mustPass(t, svc4)
	svc5, _ := h.service(t, cfg)
	mustPass(t, svc5)
	assertPushCounts(t, h, "after filtered B lists R again", 1, 2)
	if want := map[string]int{"3": 1, "4": 1, "5": 1}; !maps.Equal(countStrings(h.priorities), want) {
		t.Fatalf("priorities = %v, want 3, 4 and 5 once each", h.priorities)
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`, `"held"`})
}

func checkUnfilteredCompleteHeldKeepsFilteredPending(t *testing.T) {
	h := newMultiHFStandIn(t)
	_, srcB, _ := threeSharedSources()
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	cfg := initTwoSinkHeldRoute(t, h, unfilteredA, srcB, true, false)
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-1"] = true

	svc, _ := h.service(t, cfg)
	topic1Key := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[0].key
	mustFailPass(t, svc)
	assertPushCounts(t, h, "both held sinks up while topic-1 down", 0, 2)
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topic1Key}, true)
}

func assertPendingRecord(t *testing.T, stateDir, id, route string, wantSinks []string, wantFiltered bool) {
	t.Helper()
	loaded, err := LoadState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	got := loaded.Pending(id, route)
	if got.Filtered != wantFiltered || !slices.Equal(got.Sinks, wantSinks) || len(got.Unfiltered) != 0 {
		t.Fatalf("pending(%s, %s) = %+v, want sinks=%v filtered=%t unfiltered=[]", id, route, got, wantSinks, wantFiltered)
	}
}

func assertPendingMixedRecord(t *testing.T, stateDir, id, route string, wantSinks, wantUnfiltered []string) {
	t.Helper()
	loaded, err := LoadState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	got := loaded.Pending(id, route)
	if !got.Filtered || !slices.Equal(got.Sinks, wantSinks) || !slices.Equal(got.Unfiltered, wantUnfiltered) {
		t.Fatalf("pending(%s, %s) = %+v, want sinks=%v filtered=true unfiltered=%v", id, route, got, wantSinks, wantUnfiltered)
	}
}

// Neither a save failure on the first post nor stopping the process right after the first post
// loses the second sink or repeats the first once saved.
func TestHeldTwoSinksUnsavedOrStoppedAfterFirstPost(t *testing.T) {
	t.Run("unsaved_after_first_post", checkHeldTwoSinksUnsavedAfterFirstPost)
	t.Run("process_stops_after_first_saved_post", checkHeldTwoSinksStoppedAfterFirstPost)
}

func checkHeldTwoSinksUnsavedAfterFirstPost(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := initTwoSinkHeldRoute(t, h, srcA, srcB, false, false)
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"

	svc, _ := h.service(t, cfg)
	broken := unwritableDir(t)
	h.onPost = func(path, prio string) {
		if path == "/topic-d" && prio == "3" {
			svc.state.mu.Lock()
			svc.state.stateDir = broken
			svc.state.mu.Unlock()
		}
	}
	if err := svc.RunPass(context.Background()); err == nil || !strings.Contains(err.Error(), "delivery:hf:a/r") {
		t.Fatalf("RunPass with broken save = %v, want delivery:hf:a/r", err)
	}
	if !slices.Equal(h.priorities, []string{"3"}) {
		t.Fatalf("priorities after unsaved first post = %v, want [3]", h.priorities)
	}

	h.onPost = nil
	svc.state.stateDir = cfg.ReleaseWatch.StateDir
	mustPass(t, svc)
	if svc.state.Unsaved() {
		t.Fatal("state still unsaved after recovery pass")
	}
	reloaded, _ := h.service(t, cfg)
	mustPass(t, reloaded)
	if !slices.Equal(h.priorities, []string{"3", "5"}) {
		t.Fatalf("priorities after save recovery and reload = %v, want [3 5]", h.priorities)
	}
}

func checkHeldTwoSinksStoppedAfterFirstPost(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := initTwoSinkHeldRoute(t, h, srcA, srcB, false, false)
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-d@5"] = true

	// Capture the seen-set file on disk right after priority 3 saved, before priority 5 finishes.
	var midPassDisk []byte
	var midPassErr error
	h.onPost = func(path, prio string) {
		if path == "/topic-d" && prio == "5" {
			midPassDisk, midPassErr = fs.ReadFile(os.DirFS(cfg.ReleaseWatch.StateDir), SeenFileName)
		}
	}
	svc1, _ := h.service(t, cfg)
	mustFailPass(t, svc1)
	if midPassErr != nil || len(midPassDisk) == 0 || !slices.Equal(h.priorities, []string{"3"}) {
		t.Fatalf("mid-pass err=%v len=%d priorities=%v, want nil, non-empty and [3]", midPassErr, len(midPassDisk), h.priorities)
	}

	h.onPost = nil
	h.downSinks["/topic-d@5"] = false
	stoppedCfg := cfg
	stoppedCfg.ReleaseWatch.StateDir = writeSeenFile(t, string(midPassDisk))
	svc2, _ := h.service(t, stoppedCfg)
	mustPass(t, svc2)
	svc3, _ := h.service(t, stoppedCfg)
	mustPass(t, svc3)
	if !slices.Equal(h.priorities, []string{"3", "5"}) {
		t.Fatalf("priorities after restart from mid-pass disk = %v, want [3 5]", h.priorities)
	}
}

// When both sinks of the held destination are down, the held entry stays as the only record
// without writing an open delivery, and the next pass delivers each sink once.
func TestHeldTwoSinksBothDownKeepsHeldOnly(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := initTwoSinkHeldRoute(t, h, srcA, srcB, false, false)
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-d"] = true

	svc1, _ := h.service(t, cfg)
	mustFailPass(t, svc1)
	if h.tries["/topic-d"] != 2 {
		t.Fatalf("tries while both sinks down = %d, want 2", h.tries["/topic-d"])
	}
	checkSeenFile(t, cfg, []string{`"held"`}, []string{`"pending"`})

	h.downSinks["/topic-d"] = false
	svc2, _ := h.service(t, cfg)
	mustPass(t, svc2)
	checkSeenFile(t, cfg, []string{`"delivered"`}, []string{`"pending"`, `"held"`})
	if !slices.Equal(h.priorities, []string{"3", "5"}) {
		t.Fatalf("priorities on recovery pass = %v, want [3 5]", h.priorities)
	}

	svc3, _ := h.service(t, cfg)
	mustPass(t, svc3)
	if !slices.Equal(h.priorities, []string{"3", "5"}) {
		t.Fatalf("priorities on extra pass = %v, want still [3 5]", h.priorities)
	}
}

// On a route with two unheld sinks of one destination and one sink of another destination, when
// one of the two and the other destination are down, the open delivery written to the seen-set
// file lists each missing sink key once.
func TestUnheldMultiSinkOpenDeliveryListsEachMissingKeyOnce(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, _, _ := threeSharedSources()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks: []config.ReleaseWatchSink{
				{Ntfy: &config.NtfySink{Topic: "topic-same", Priority: 3}},
				{Ntfy: &config.NtfySink{Topic: "topic-same", Priority: 5}},
				{Ntfy: &config.NtfySink{Topic: "topic-other", Priority: 4}},
			},
		}},
	}
	h.models["a"] = "[" + model("a/1", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-same@5"] = true
	h.downSinks["/topic-other"] = true

	svc, _ := h.service(t, cfg)
	sinks := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)
	wantMissing := []string{sinks[1].key, sinks[2].key}
	mustFailPass(t, svc)

	var sf SeenFile
	if err := json.Unmarshal(readStateFileBytes(t, cfg.ReleaseWatch.StateDir, SeenFileName), &sf); err != nil {
		t.Fatal(err)
	}
	if got := sf.Pending["hf:a/1"]["rt"].Sinks; !slices.Equal(got, wantMissing) {
		t.Fatalf("written pending sinks = %v, want each missing key once %v", got, wantMissing)
	}
}
