package releasewatch

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

// openSinkSetup describes a route whose topic-s sink has an open delivery from one source
// before further destinations are added.
type openSinkSetup struct {
	openKey     string // model list that openSrc reads
	openSrc     config.ReleaseWatchSource
	sources     []config.ReleaseWatchSource // sources of the route once the destinations are added
	openModels  string                      // models listed when the delivery to topic-s fails
	startModels string                      // models listed at the start point of the new destinations
	dFirst      bool                        // new sinks stand before topic-s
	dSinks      []config.ReleaseWatchSink
}

func initOpenSinkAndStartedDest(t *testing.T, h *multiHFStandIn, in openSinkSetup) (config.Config, string) {
	t.Helper()
	sSink := config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-s", Priority: 4}}
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: []config.ReleaseWatchSource{in.openSrc},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-ok"}}, sSink},
		}},
	}
	h.models[in.openKey] = in.openModels
	h.downSinks["/topic-s"] = true
	svc, _ := h.service(t, cfg)
	sKey := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[1].key
	mustFailPass(t, svc)

	sinks := append([]config.ReleaseWatchSink{sSink}, in.dSinks...)
	if in.dFirst {
		sinks = append(slices.Clone(in.dSinks), sSink)
	}
	cfg.ReleaseWatch.Routes[0].Sources = slices.Clone(in.sources)
	cfg.ReleaseWatch.Routes[0].Sinks = sinks
	h.models["a"], h.models["b"], h.models["c"] = in.startModels, in.startModels, in.startModels
	startSvc, _ := h.service(t, cfg)
	if in.startModels != "[]" {
		mustFailPass(t, startSvc)
	} else {
		mustPass(t, startSvc)
	}
	clear(h.tries)
	h.pushed = make(map[string][]string)
	h.priorities = nil
	return cfg, sKey
}

// A destination whose start point missed an unlisted release gets it once when relisted while
// another sink on the route stays down with an open delivery, without losing room to the down
// sink, and does not get it again when the down sink recovers.
func TestNewDestinationGetsRelistedReleaseBesideOpenDelivery(t *testing.T) {
	for _, dFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("d_first_%t", dFirst), func(t *testing.T) {
			checkRelistedBesideOpenDelivery(t, dFirst)
		})
	}
}

func checkRelistedBesideOpenDelivery(t *testing.T, dFirst bool) {
	t.Helper()
	h := newMultiHFStandIn(t)
	srcA, _, _ := threeSharedSources()
	relX := model("a/x", "text-ranking", 1, apache)
	relOld := model("a/old", "text-ranking", 1, apache)
	dSink := config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-d"}}
	cfg, sKey := initOpenSinkAndStartedDest(t, h, openSinkSetup{
		openKey: "a", openSrc: srcA, sources: []config.ReleaseWatchSource{srcA},
		openModels: "[" + relX + "," + relOld + "]", startModels: "[" + relOld + "]",
		dFirst: dFirst, dSinks: []config.ReleaseWatchSink{dSink},
	})

	cfg.ReleaseWatch.PerSourceCap = 1
	h.models["a"] = "[" + relX + "," + relOld + "]"
	for pass := 1; pass <= 2; pass++ {
		svc, _ := h.service(t, cfg)
		mustFailPass(t, svc)
		if len(h.pushed["/topic-s"]) != 0 || len(h.pushed["/topic-d"]) != 1 {
			t.Fatalf("pass %d while topic-s down: s=%d d=%d, want 0 and 1",
				pass, len(h.pushed["/topic-s"]), len(h.pushed["/topic-d"]))
		}
	}
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/x", "rt", []string{sKey}, true)

	h.downSinks["/topic-s"] = false
	cfg.ReleaseWatch.PerSourceCap = 3
	for pass := 1; pass <= 2; pass++ {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	if len(h.pushed["/topic-s"]) != 2 || len(h.pushed["/topic-d"]) != 1 {
		t.Fatalf("after topic-s recovery: s=%d d=%d, want 2 and 1",
			len(h.pushed["/topic-s"]), len(h.pushed["/topic-d"]))
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

// When the new destination also fails (or one of two sinks for it fails), its owed sinks enter
// the open delivery, survive save and reload, and finish once in either recovery order.
func TestUnheldDestinationDownEntersOpenDeliveryAndReloads(t *testing.T) {
	t.Run("both_recover_after_reload", func(t *testing.T) { checkBothDownThenRecover(t, "both") })
	t.Run("s_recovers_first", func(t *testing.T) { checkBothDownThenRecover(t, "s_first") })
	t.Run("d_recovers_first", func(t *testing.T) { checkBothDownThenRecover(t, "d_first") })
	t.Run("two_sinks_of_d_one_takes_one_fails", checkTwoSinksOfDPartialBesideOpen)
}

func checkBothDownThenRecover(t *testing.T, order string) {
	t.Helper()
	h := newMultiHFStandIn(t)
	srcA, _, _ := threeSharedSources()
	relX := model("a/x", "text-ranking", 1, apache)
	dSink := config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-d"}}
	cfg, sKey := initOpenSinkAndStartedDest(t, h, openSinkSetup{
		openKey: "a", openSrc: srcA, sources: []config.ReleaseWatchSource{srcA},
		openModels: "[" + relX + "]", startModels: "[]",
		dFirst: order == "d_first", dSinks: []config.ReleaseWatchSink{dSink},
	})
	probe, _ := h.service(t, cfg)
	allKeys := sinkKeys(openSinks(probe.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil))
	dKey := allKeys[1]
	if order == "d_first" {
		dKey = allKeys[0]
	}

	h.downSinks["/topic-d"] = true
	h.models["a"] = "[" + relX + "]"
	downSvc, _ := h.service(t, cfg)
	mustFailPass(t, downSvc)
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/x", "rt", []string{sKey, dKey}, true)

	finishBothDownRecovery(t, h, cfg, order, sKey, dKey)
}

func finishBothDownRecovery(t *testing.T, h *multiHFStandIn, cfg config.Config, order, sKey, dKey string) {
	t.Helper()
	switch order {
	case "s_first":
		h.downSinks["/topic-s"] = false
		mid, _ := h.service(t, cfg)
		mustFailPass(t, mid)
		assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/x", "rt", []string{dKey}, true)
	case "d_first":
		h.downSinks["/topic-d"] = false
		mid, _ := h.service(t, cfg)
		mustFailPass(t, mid)
		assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/x", "rt", []string{sKey}, true)
	}
	h.downSinks["/topic-s"], h.downSinks["/topic-d"] = false, false
	for range 2 {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	if len(h.pushed["/topic-s"]) != 1 || len(h.pushed["/topic-d"]) != 1 {
		t.Fatalf("order=%s pushes s=%d d=%d, want 1 and 1",
			order, len(h.pushed["/topic-s"]), len(h.pushed["/topic-d"]))
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

func checkTwoSinksOfDPartialBesideOpen(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, _, _ := threeSharedSources()
	relX := model("a/x", "text-ranking", 1, apache)
	dSinks := []config.ReleaseWatchSink{
		{Ntfy: &config.NtfySink{Topic: "topic-d", Priority: 3}},
		{Ntfy: &config.NtfySink{Topic: "topic-d", Priority: 5}},
	}
	cfg, sKey := initOpenSinkAndStartedDest(t, h, openSinkSetup{
		openKey: "a", openSrc: srcA, sources: []config.ReleaseWatchSource{srcA},
		openModels: "[" + relX + "]", startModels: "[]",
		dSinks: dSinks,
	})
	probe, _ := h.service(t, cfg)
	d5Key := openSinks(probe.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[2].key

	h.downSinks["/topic-d@5"] = true
	h.models["a"] = "[" + relX + "]"
	svc1, _ := h.service(t, cfg)
	mustFailPass(t, svc1)
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/x", "rt", []string{sKey, d5Key}, true)

	h.downSinks["/topic-d@5"], h.downSinks["/topic-s"] = false, false
	for range 2 {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	if want := map[string]int{"3": 1, "4": 1, "5": 1}; !maps.Equal(countStrings(h.priorities), want) {
		t.Fatalf("priorities = %v, want 3, 4 and 5 once each", h.priorities)
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

// An unfiltered source delivers a relisted release to the new destination while keeping the
// existing sink's filtered open record closed and unchanged.
func TestUnfilteredSourceDeliversToNewDestinationKeepingFilteredPending(t *testing.T) {
	h := newMultiHFStandIn(t)
	_, filteredB, _ := threeSharedSources()
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	const unknownRel = `{"id":"a/x","pipeline_tag":"text-ranking"}`
	dSink := config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-d"}}
	cfg, sKey := initOpenSinkAndStartedDest(t, h, openSinkSetup{
		openKey: "b", openSrc: filteredB, sources: []config.ReleaseWatchSource{filteredB, unfilteredA},
		openModels: "[" + unknownRel + "]", startModels: "[]",
		dSinks: []config.ReleaseWatchSink{dSink},
	})

	h.downSinks["/topic-s"] = false
	h.models["b"] = "[]"
	h.models["a"] = "[" + unknownRel + "]"
	for range 2 {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	if len(h.pushed["/topic-s"]) != 0 || len(h.pushed["/topic-d"]) != 1 {
		t.Fatalf("unfiltered pass: s=%d d=%d, want 0 and 1",
			len(h.pushed["/topic-s"]), len(h.pushed["/topic-d"]))
	}
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/x", "rt", []string{sKey}, true)

	h.models["b"] = "[" + unknownRel + "]"
	for range 2 {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	if len(h.pushed["/topic-s"]) != 1 || len(h.pushed["/topic-d"]) != 1 ||
		!strings.Contains(h.pushed["/topic-s"][0], "unknown: parameter count, license") {
		t.Fatalf("after filtered B lists a/x: s=%v d=%v", h.pushed["/topic-s"], h.pushed["/topic-d"])
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

// When the new destination fails from a filtered source beside an unfiltered open record, or
// from an unfiltered source beside a filtered open record, each key keeps its own source rule.
func TestFailedNewDestinationKeepsOwnSourceRuleBesideOpenRecord(t *testing.T) {
	t.Run("filtered_d_beside_unfiltered_s", func(t *testing.T) { checkMixedFailedNewDest(t, false) })
	t.Run("unfiltered_d_beside_filtered_s", func(t *testing.T) { checkMixedFailedNewDest(t, true) })
}

func checkMixedFailedNewDest(t *testing.T, sFiltered bool) {
	t.Helper()
	h := newMultiHFStandIn(t)
	_, filteredB, _ := threeSharedSources()
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	const unknownRel = `{"id":"a/x","pipeline_tag":"text-ranking"}`
	openKey, openSrc := "a", unfilteredA
	if sFiltered {
		openKey, openSrc = "b", filteredB
	}
	dSink := config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-d"}}
	cfg, sKey := initOpenSinkAndStartedDest(t, h, openSinkSetup{
		openKey: openKey, openSrc: openSrc, sources: []config.ReleaseWatchSource{filteredB, unfilteredA},
		openModels: "[" + unknownRel + "]", startModels: "[]",
		dSinks: []config.ReleaseWatchSink{dSink},
	})
	probe, _ := h.service(t, cfg)
	dKey := openSinks(probe.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[1].key

	h.downSinks["/topic-d"] = true
	wantUnfilteredKey, wantUnfilteredTopic, wantFilteredKey := sKey, "/topic-s", dKey
	if sFiltered {
		h.models["b"], h.models["a"] = "[]", "["+unknownRel+"]"
		wantUnfilteredKey, wantUnfilteredTopic, wantFilteredKey = dKey, "/topic-d", sKey
	} else {
		h.models["b"], h.models["a"] = "["+unknownRel+"]", "[]"
	}
	downSvc, _ := h.service(t, cfg)
	mustFailPass(t, downSvc)
	assertPendingMixedRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/x", "rt",
		[]string{sKey, dKey}, []string{wantUnfilteredKey})

	verifyMixedNewDestRecovery(t, h, cfg, unknownRel, wantUnfilteredTopic, wantFilteredKey)
}

func verifyMixedNewDestRecovery(
	t *testing.T,
	h *multiHFStandIn,
	cfg config.Config,
	unknownRel, wantUnfilteredTopic, wantFilteredKey string,
) {
	t.Helper()
	h.downSinks["/topic-s"], h.downSinks["/topic-d"] = false, false
	h.models["b"], h.models["a"] = "[]", "["+unknownRel+"]"
	unfilteredSvc, _ := h.service(t, cfg)
	mustPass(t, unfilteredSvc)
	if len(h.pushed[wantUnfilteredTopic]) != 1 || len(h.pushed["/topic-s"])+len(h.pushed["/topic-d"]) != 1 {
		t.Fatalf("unfiltered recovery pushes = %v, want only %s once", h.pushed, wantUnfilteredTopic)
	}
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/x", "rt", []string{wantFilteredKey}, true)

	h.models["b"] = "[" + unknownRel + "]"
	for range 2 {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	if len(h.pushed["/topic-s"]) != 1 || len(h.pushed["/topic-d"]) != 1 {
		t.Fatalf("final pushes s=%d d=%d, want 1 and 1", len(h.pushed["/topic-s"]), len(h.pushed["/topic-d"]))
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

// Changing labels or priority on one of two same-target sinks while the target is not yet in
// delivered makes no second delivery beside the remaining open sink of that target.
func TestOpenTargetChangedSettingsAmongSameTargetSinksDoesNotDeliverTwice(t *testing.T) {
	t.Run("ntfy_priority", checkChangedPriorityAmongSameTargetSinks)
	t.Run("github_issue_labels", checkChangedLabelsAmongSameTargetSinks)
}

func checkChangedPriorityAmongSameTargetSinks(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, _, _ := threeSharedSources()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks: []config.ReleaseWatchSink{
				{Ntfy: &config.NtfySink{Topic: "topic-ok", Priority: 4}},
				{Ntfy: &config.NtfySink{Topic: "topic-s", Priority: 3}},
				{Ntfy: &config.NtfySink{Topic: "topic-s", Priority: 5}},
			},
		}},
	}
	h.models["a"] = "[" + model("a/x", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-s"] = true
	svc, _ := h.service(t, cfg)
	mustFailPass(t, svc)

	h.downSinks["/topic-s"] = false
	h.priorities = nil
	cfg.ReleaseWatch.Routes[0].Sinks[2].Ntfy.Priority = 6
	for range 2 {
		reloaded, _ := h.service(t, cfg)
		mustPass(t, reloaded)
	}
	if !slices.Equal(h.priorities, []string{"3"}) {
		t.Fatalf("priorities delivered to topic-s = %v, want only [3]", h.priorities)
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

func checkChangedLabelsAmongSameTargetSinks(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{
		{Ntfy: &config.NtfySink{Topic: "topic"}},
		{GitHubIssue: &config.GitHubIssueSink{Repo: "owner/s", Labels: []string{"l1"}}},
		{GitHubIssue: &config.GitHubIssueSink{Repo: "owner/s", Labels: []string{"l2"}}},
	}
	hub := &fakeHub{models: "[" + model("a/x", "text-ranking", 1, apache) + "]", failIssues: true}
	svc, _ := hubService(t, hub, cfg)
	mustFailPass(t, svc)

	hub.failIssues = false
	cfg.ReleaseWatch.Routes[0].Sinks[2].GitHubIssue.Labels = []string{"l3"}
	for range 2 {
		reloaded, _ := hubService(t, hub, cfg)
		mustPass(t, reloaded)
	}
	if len(hub.issues) != 1 || !slices.Equal(hub.issues[0].Labels, []string{"l1"}) {
		t.Fatalf("issues filed = %+v, want one issue with labels [l1]", hub.issues)
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

// A new destination whose first complete poll lists the release with an open delivery records
// it at that start point and receives nothing while the other sink stays open or recovers.
func TestNewDestinationStartPointListingOpenReleaseDoesNotDeliver(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, _, _ := threeSharedSources()
	relX := model("a/x", "text-ranking", 1, apache)
	dSink := config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-d"}}
	cfg, _ := initOpenSinkAndStartedDest(t, h, openSinkSetup{
		openKey: "a", openSrc: srcA, sources: []config.ReleaseWatchSource{srcA},
		openModels: "[" + relX + "]", startModels: "[" + relX + "]",
		dSinks: []config.ReleaseWatchSink{dSink},
	})

	stillDown, _ := h.service(t, cfg)
	mustFailPass(t, stillDown)
	if h.tries["/topic-d"] != 0 {
		t.Fatalf("tries to topic-d while topic-s open = %d, want 0", h.tries["/topic-d"])
	}

	h.downSinks["/topic-s"] = false
	for range 2 {
		svc, _ := h.service(t, cfg)
		mustPass(t, svc)
	}
	if len(h.pushed["/topic-s"]) != 1 || h.tries["/topic-d"] != 0 {
		t.Fatalf("after recovery: pushed s=%d, tries d=%d, want 1 and 0",
			len(h.pushed["/topic-s"]), h.tries["/topic-d"])
	}
}
