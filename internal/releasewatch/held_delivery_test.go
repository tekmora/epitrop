package releasewatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

func threeSharedSources() (config.ReleaseWatchSource, config.ReleaseWatchSource, config.ReleaseWatchSource) {
	srcA := config.HuggingFaceSource{Org: "a", Order: config.HuggingFaceOrderNewest}
	srcB := config.HuggingFaceSource{PipelineTag: "text-ranking", Order: config.HuggingFaceOrderNewest}
	srcC := config.HuggingFaceSource{PipelineTag: "text-ranking", Order: config.HuggingFaceOrderTrending}
	return config.ReleaseWatchSource{HuggingFace: &srcA},
		config.ReleaseWatchSource{HuggingFace: &srcB},
		config.ReleaseWatchSource{HuggingFace: &srcC}
}

func initTargetWithFirstSource(t *testing.T, h *multiHFStandIn, sources []config.ReleaseWatchSource) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: sources[:1],
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "seed-topic"}}},
		}},
	}
	h.models["a"] = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	cfg.ReleaseWatch.Routes[0].Sources = slices.Clone(sources)
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-d"}}}
	h.status["b"] = http.StatusServiceUnavailable
	h.status["c"] = http.StatusServiceUnavailable
	svc, _ = h.service(t, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass with unstarted secondary sources down = nil, want error")
	}
	h.status["b"] = 0
	h.status["c"] = 0
	clear(h.tries)
	h.pushed = make(map[string][]string)
	h.priorities = nil
	return cfg
}

// A release listed by recorded source A and starting source B reaches D once through A in both
// poll orders, with and without a save and reload between the two polls, and when B completes D.
func TestHeldStartPointDeliversThroughEarlierSource(t *testing.T) {
	for _, bFirst := range []bool{false, true} {
		for _, reloadBetween := range []bool{false, true} {
			name := fmt.Sprintf("b_first_%t_reload_%t", bFirst, reloadBetween)
			t.Run(name, func(t *testing.T) {
				checkHeldTwoSourceOrder(t, bFirst, reloadBetween)
			})
		}
	}
}

func checkHeldTwoSourceOrder(t *testing.T, bFirst, reloadBetween bool) {
	t.Helper()
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := initTargetWithFirstSource(t, h, []config.ReleaseWatchSource{srcA, srcB})
	if bFirst {
		cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{srcB, srcA}
	}
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.models["b"] = "[" + rel + "]"

	if reloadBetween {
		runSplitTwoSourcePolls(t, h, cfg, bFirst)
	} else {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	checkSeenFile(t, cfg, []string{`"started": true`}, []string{`"held"`})
	if len(h.pushed["/topic-d"]) != 1 || !strings.Contains(h.pushed["/topic-d"][0], "a/r") {
		t.Fatalf("deliveries to topic-d = %v, want [a/r] once", h.pushed["/topic-d"])
	}
	again, _ := h.service(t, cfg)
	mustPass(t, again)
	if len(h.pushed["/topic-d"]) != 1 {
		t.Fatalf("deliveries after extra pass = %v, want still 1", h.pushed["/topic-d"])
	}
}

func runSplitTwoSourcePolls(t *testing.T, h *multiHFStandIn, cfg config.Config, bFirst bool) {
	t.Helper()
	laterKey := "b"
	if bFirst {
		laterKey = "a"
	}
	h.status[laterKey] = http.StatusServiceUnavailable
	firstSvc, _ := h.service(t, cfg)
	if err := firstSvc.RunPass(context.Background()); err == nil {
		t.Fatalf("first split pass with %s down = nil, want error", laterKey)
	}
	if bFirst && len(h.pushed["/topic-d"]) != 0 {
		t.Fatalf("deliveries after B start before A polled = %v, want none", h.pushed["/topic-d"])
	}
	h.status[laterKey] = 0
	secondSvc, _ := h.service(t, cfg)
	mustPass(t, secondSvc)
}

// When a third source C starts after B, the release stays held for A alone (not B) and reaches
// D once through A.
func TestHeldStartPointWithThirdSourceDeliversOnceThroughFirst(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("split_%t", split), func(t *testing.T) {
			checkHeldThreeSources(t, split)
		})
	}
}

func checkHeldThreeSources(t *testing.T, split bool) {
	t.Helper()
	h := newMultiHFStandIn(t)
	srcA, srcB, srcC := threeSharedSources()
	cfg := initTargetWithFirstSource(t, h, []config.ReleaseWatchSource{srcA, srcB, srcC})
	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{srcB, srcC, srcA}

	rel := model("a/r", "text-ranking", 1, apache)
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.models["b"] = "[" + rel + "]"
	h.models["c"] = "[" + rel + "]"

	if split {
		runSplitThreeSourcePolls(t, h, cfg)
	} else {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	if len(h.pushed["/topic-d"]) != 1 || !strings.Contains(h.pushed["/topic-d"][0], "a/r") {
		t.Fatalf("deliveries to topic-d = %v, want [a/r] once", h.pushed["/topic-d"])
	}
	again, _ := h.service(t, cfg)
	mustPass(t, again)
	if len(h.pushed["/topic-d"]) != 1 {
		t.Fatalf("deliveries after extra pass = %v, want still 1", h.pushed["/topic-d"])
	}
}

func runSplitThreeSourcePolls(t *testing.T, h *multiHFStandIn, cfg config.Config) {
	t.Helper()
	// Pass 1: B starts while C and A fail.
	h.status["c"], h.status["a"] = http.StatusServiceUnavailable, http.StatusServiceUnavailable
	svc1, _ := h.service(t, cfg)
	mustFailPass(t, svc1)

	// Pass 2: C starts after reload while A still fails; B also polls and must not deliver.
	h.status["c"] = 0
	svc2, _ := h.service(t, cfg)
	mustFailPass(t, svc2)
	// Pass 3: B and C poll again while D is already Started=true and A still fails: still 0.
	svc3, _ := h.service(t, cfg)
	mustFailPass(t, svc3)
	if len(h.pushed["/topic-d"]) != 0 {
		t.Fatalf("deliveries before A polled = %v, want none", h.pushed["/topic-d"])
	}

	// Pass 4: A recovers and delivers once.
	h.status["a"] = 0
	svc4, _ := h.service(t, cfg)
	mustPass(t, svc4)
}

// A release listed only by starting source B from then on is never filed to D, in either poll
// order and after D is started and reloaded.
func TestHeldReleaseListedOnlyBySecondSourceNeverFiles(t *testing.T) {
	for _, bFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("b_first_%t", bFirst), func(t *testing.T) {
			h := newMultiHFStandIn(t)
			srcA, srcB, _ := threeSharedSources()
			cfg := initTargetWithFirstSource(t, h, []config.ReleaseWatchSource{srcA, srcB})
			if bFirst {
				cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{srcB, srcA}
			}
			h.models["b"] = "[" + model("b/only", "text-ranking", 1, apache) + "]"
			svc, _ := h.service(t, cfg)
			mustPass(t, svc)
			reloaded, _ := h.service(t, cfg)
			mustPass(t, reloaded)
			if len(h.pushed["/topic-d"]) != 0 {
				t.Fatalf("deliveries for release listed only by B = %v, want none", h.pushed["/topic-d"])
			}
		})
	}
}

// On a route with started destination D1 and held destination D, an item polled by starting
// source B is delivered only to D1, and later reaches D once when A lists it.
func TestHeldRouteWithStartedAndHeldDestinationsDeliversOnlyToStarted(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-d1"}}},
		}},
	}
	h.models["a"] = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	// Add unstarted topic-d beside started topic-d1, and record only srcA on topic-d first.
	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{srcA, srcB}
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{
		{Ntfy: &config.NtfySink{Topic: "topic-d1"}},
		{Ntfy: &config.NtfySink{Topic: "topic-d"}},
	}
	h.status["b"] = http.StatusServiceUnavailable
	svc, _ = h.service(t, cfg)
	mustFailPass(t, svc)
	h.pushed = make(map[string][]string)

	// Poll B first with new a/r while A still lists only a/0: only topic-d1 gets a/r.
	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{srcB, srcA}
	h.status["b"] = 0
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + rel + "]"
	svc, _ = h.service(t, cfg)
	mustPass(t, svc)
	mustPass(t, svc)
	if len(h.pushed["/topic-d1"]) != 1 || len(h.pushed["/topic-d"]) != 0 {
		t.Fatalf("after B only: d1=%d d=%d, want 1 and 0", len(h.pushed["/topic-d1"]), len(h.pushed["/topic-d"]))
	}

	// Once A also lists a/r, only topic-d gets it.
	h.models["a"] = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	reloaded, _ := h.service(t, cfg)
	mustPass(t, reloaded)
	if len(h.pushed["/topic-d1"]) != 1 || len(h.pushed["/topic-d"]) != 1 {
		t.Fatalf("after A lists a/r: d1=%d d=%d, want 1 and 1", len(h.pushed["/topic-d1"]), len(h.pushed["/topic-d"]))
	}
}

// Upgrading a version 2 file with an open delivery when no routes are configured drops the open
// delivery with its log line and writes the .v2 backup on both watch seed and watch run, and
// sends nothing old when the route returns.
func TestUpgradeVersionTwoWithoutRoutesDropsOpenDeliveries(t *testing.T) {
	for _, useSeed := range []bool{true, false} {
		name := "run"
		if useSeed {
			name = "seed"
		}
		t.Run(name, func(t *testing.T) {
			checkUpgradeV2WithoutRoutes(t, useSeed)
		})
	}
}

func checkUpgradeV2WithoutRoutes(t *testing.T, useSeed bool) {
	t.Helper()
	src := rerankSource()
	fullCfg := hubConfig(t, src)
	pushSinks(fullCfg, "topic-a")
	hub := &fakeHub{models: "[" + model("a/half", "text-ranking", 1, apache) + "]"}
	probe, _ := hubService(t, hub, fullCfg)
	tries := topicServer(t, hub, probe, nil)
	sinkKey := openSinks(probe.client.sinkServers(), fullCfg.ReleaseWatch.Routes[0].Sinks, nil)[0].key

	dir := fullCfg.ReleaseWatch.StateDir
	v2Bytes := []byte(fmt.Sprintf(
		"{\"version\":2,\"seen\":{\"hf:a/half\":\"2026-12-25T00:00:00Z\"},\"pending\":{\"hf:a/half\":{\"rt\":{\"sinks\":[%q],\"filtered\":true}}}}\n",
		sinkKey,
	))
	if err := os.WriteFile(filepath.Join(dir, SeenFileName), v2Bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	noRoutes := fullCfg
	noRoutes.ReleaseWatch.Routes = nil
	svc, stdout := hubService(t, hub, noRoutes)
	svc.client.ntfyBaseURL = probe.client.ntfyBaseURL
	if useSeed {
		if err := svc.Seed(context.Background()); err != nil {
			t.Fatal(err)
		}
	} else {
		mustPass(t, svc)
	}

	wantDrop := fmt.Sprintf("release-watch: dropped the open delivery of hf:a/half to %s: route rt no longer has that sink\n", sinkKey)
	if strings.Count(stdout.String(), wantDrop) != 1 {
		t.Fatalf("upgrade without routes log = %s, want one %q", stdout, wantDrop)
	}
	if got := readStateFileBytes(t, dir, SeenFileName+".v2"); !bytes.Equal(got, v2Bytes) {
		t.Fatalf("backup .v2 = %q, want %q", got, v2Bytes)
	}
	checkSeenFile(t, fullCfg, []string{`"version": 3`}, []string{`"pending"`, `"destinations"`})

	returned, _ := hubService(t, hub, fullCfg)
	returned.client.ntfyBaseURL = probe.client.ntfyBaseURL
	clear(tries)
	mustPass(t, returned)
	if len(tries) != 0 {
		t.Fatalf("deliveries when route returns = %v, want none", tries)
	}
}

// When two sinks on one route share a destination and one took R while the other still has an
// open delivery of R, a later start point of another source does not count R in starts now.
func TestStartPointCountSkipsOpenDeliveryOnTwoSinksSameDestination(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "route-a",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "seed-topic"}}},
		}},
	}
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	// Switch to unstarted topic-d with two priorities on route-a and srcB on route-b; start srcA.
	cfg.ReleaseWatch.Routes = []config.ReleaseWatchRoute{
		{
			Name:    "route-a",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks: []config.ReleaseWatchSink{
				{Ntfy: &config.NtfySink{Topic: "topic-d", Priority: 3}},
				{Ntfy: &config.NtfySink{Topic: "topic-d", Priority: 5}},
			},
		},
		{
			Name:    "route-b",
			Sources: []config.ReleaseWatchSource{srcB},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-d", Priority: 4}}},
		},
	}
	h.status["b"] = http.StatusServiceUnavailable
	svc, _ = h.service(t, cfg)
	mustFailPass(t, svc)

	// srcA lists a/r: priority 3 takes it (putting topic-d in delivered), priority 5 fails (pending).
	rel := model("a/r", "text-ranking", 1, apache)
	h.models["a"] = "[" + rel + "]"
	h.downSinks["/topic-d@5"] = true
	svc, _ = h.service(t, cfg)
	mustFailPass(t, svc)

	// Put route-b first so srcB starts on topic-d listing a/r and b/only while priority 5 is open.
	slices.Reverse(cfg.ReleaseWatch.Routes)
	h.status["b"] = 0
	h.downSinks["/topic-d@5"] = false
	h.models["b"] = "[" + rel + "," + model("b/only", "text-ranking", 1, apache) + "]"
	h.priorities = nil
	reloaded, stdout := h.service(t, cfg)
	mustPass(t, reloaded)

	target := reloaded.client.sinkServers().target(config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-d"}})
	wantLine := fmt.Sprintf("release-watch: destination %s starts now: 1 releases of hf:text-ranking recorded as seen, nothing filed\n", target)
	if strings.Count(stdout.String(), wantLine) != 1 {
		t.Fatalf("log = %s, want one %q (excluding open a/r)", stdout, wantLine)
	}
	if want := map[string]int{"5": 1}; !maps.Equal(countStrings(h.priorities), want) {
		t.Fatalf("retry priorities = %v, want only priority 5 once", h.priorities)
	}
}

func countStrings(items []string) map[string]int {
	counts := make(map[string]int, len(items))
	for i := 0; i < len(items); i++ {
		counts[items[i]]++
	}
	return counts
}

// Source A completes its start before B. What only A lists then counts as delivered when B
// lists it later, and what only B lists at its own start is filed once A lists it.
func TestFirstStartedSourceDecidesAboutOneSidedReleases(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB, _ := threeSharedSources()
	cfg := initTargetWithFirstSource(t, h, []config.ReleaseWatchSource{srcA, srcB})
	onlyA := model("a/0", "text-ranking", 1, apache)
	onlyB := model("a/r", "text-ranking", 1, apache)
	h.models["b"] = "[" + onlyB + "]"
	starting, _ := h.service(t, cfg)
	mustPass(t, starting)
	if len(h.pushed["/topic-d"]) != 0 {
		t.Fatalf("deliveries when B starts = %v, want none", h.pushed["/topic-d"])
	}
	h.models["a"] = "[" + onlyA + "," + onlyB + "]"
	h.models["b"] = h.models["a"]
	for range 2 {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	if len(h.pushed["/topic-d"]) != 1 || !strings.Contains(h.pushed["/topic-d"][0], "a/r") {
		t.Fatalf("deliveries once both list both = %v, want [a/r] once", h.pushed["/topic-d"])
	}
}

// A release held for an earlier source is not sent while only a later source lists it. Taking
// the target out of delivered or held by hand makes the release new for that destination.
func TestTargetRemovedFromTheFileGetsTheReleaseAgain(t *testing.T) {
	for _, tc := range []struct{ block, release string }{
		{"", ""}, {"delivered", "a/0"}, {"held", "b/0"},
	} {
		t.Run("edited block "+tc.block, func(t *testing.T) {
			h := newMultiHFStandIn(t)
			srcA, srcB, _ := threeSharedSources()
			cfg := initTargetWithFirstSource(t, h, []config.ReleaseWatchSource{srcA, srcB})
			h.models["b"] = "[" + model("b/0", "text-ranking", 1, apache) + "]"
			starting, _ := h.service(t, cfg)
			mustPass(t, starting)
			want := 0
			if tc.block != "" {
				want = 1
				removeTargetInFile(t, cfg, tc.block, "hf:"+tc.release)
			}
			for range 2 {
				svc, _ := h.service(t, cfg)
				mustPass(t, svc)
			}
			got := h.pushed["/topic-d"]
			if len(got) != want || (want == 1 && !strings.Contains(got[0], tc.release)) {
				t.Fatalf("deliveries = %v, want %d of %q", got, want, tc.release)
			}
		})
	}
}

// removeTargetInFile takes the only target of a release out of a block of the seen-set file.
func removeTargetInFile(t *testing.T, cfg config.Config, block, id string) {
	t.Helper()
	var file map[string]any
	if err := json.Unmarshal([]byte(seenFile(t, cfg)), &file); err != nil {
		t.Fatal(err)
	}
	entries, ok := file[block].(map[string]any)
	if !ok || entries[id] == nil {
		t.Fatalf("seen-set block %s = %v, want an entry for %s", block, file[block], id)
	}
	delete(entries, id)
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(cfg.ReleaseWatch.StateDir, SeenFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}
