package releasewatch

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

func initMixedPendingRoute(t *testing.T, h *multiHFStandIn, sources []config.ReleaseWatchSource, topics ...string) (config.Config, []string) {
	t.Helper()
	sinks := make([]config.ReleaseWatchSink, 0, len(topics))
	for i := 0; i < len(topics); i++ {
		sinks = append(sinks, config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: topics[i]}})
	}
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{Name: "rt", Sources: sources, Sinks: sinks}},
	}
	h.models["a"] = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	h.models["b"] = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)
	clear(h.tries)
	h.pushed = make(map[string][]string)
	h.priorities = nil
	keys := sinkKeys(openSinks(svc.client.sinkServers(), sinks, nil))
	return cfg, keys
}

// A pending record with both a filtered sink and an unfiltered sink survives saving and
// reloading into fresh services across both source orders.
func TestMixedPendingSurvivesSaveAndReloadInBothSourceOrders(t *testing.T) {
	for _, unfilteredFirst := range []bool{false, true} {
		for _, bothListOnRecovery := range []bool{false, true} {
			name := fmt.Sprintf("unfiltered_first_%t_both_list_%t", unfilteredFirst, bothListOnRecovery)
			t.Run(name, func(t *testing.T) {
				checkMixedPendingReloadOrders(t, unfilteredFirst, bothListOnRecovery)
			})
		}
	}
}

func checkMixedPendingReloadOrders(t *testing.T, unfilteredFirst, bothListOnRecovery bool) {
	t.Helper()
	h := newMultiHFStandIn(t)
	_, srcB, _ := threeSharedSources()
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	sources := []config.ReleaseWatchSource{srcB, unfilteredA}
	if unfilteredFirst {
		slices.Reverse(sources)
	}
	cfg, keys := initMixedPendingRoute(t, h, sources, "topic-f", "topic-u")
	topicFKey, topicUKey := keys[0], keys[1]

	svc, _ := h.service(t, cfg)
	svc.state.MarkSeen("hf:a/r")
	svc.state.SetPending("hf:a/r", "rt", pendingDelivery{
		Sinks: []string{topicFKey, topicUKey}, Filtered: true, Unfiltered: []string{topicUKey},
	})
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}

	const unknownRel = `{"id":"a/r","pipeline_tag":"text-ranking"}`
	h.models["a"] = "[" + unknownRel + "]"
	h.models["b"] = "[" + unknownRel + "]"
	h.downSinks["/topic-f"] = true
	h.downSinks["/topic-u"] = true
	downReload, _ := h.service(t, cfg)
	mustFailPass(t, downReload)
	assertPendingMixedRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topicFKey, topicUKey}, []string{topicUKey})

	h.downSinks["/topic-f"] = false
	h.downSinks["/topic-u"] = false
	assertMixedPendingRecovery(t, h, cfg, topicFKey, unknownRel, unfilteredFirst, bothListOnRecovery)
}

func assertMixedPendingRecovery(t *testing.T, h *multiHFStandIn, cfg config.Config, topicFKey, rel string, unfilteredFirst, bothList bool) {
	t.Helper()
	if !bothList {
		h.models["b"] = "[]"
		unfilteredOnly, _ := h.service(t, cfg)
		mustPass(t, unfilteredOnly)
		if len(h.pushed["/topic-f"]) != 0 || len(h.pushed["/topic-u"]) != 1 {
			t.Fatalf("only unfiltered A listing: topic-f=%d topic-u=%d, want 0 and 1", len(h.pushed["/topic-f"]), len(h.pushed["/topic-u"]))
		}
		assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topicFKey}, true)
		h.models["b"] = "[" + rel + "]"
	}
	done, _ := h.service(t, cfg)
	mustPass(t, done)
	again, _ := h.service(t, cfg)
	mustPass(t, again)
	if len(h.pushed["/topic-f"]) != 1 || len(h.pushed["/topic-u"]) != 1 {
		t.Fatalf("deliveries topic-f=%d topic-u=%d, want 1 and 1", len(h.pushed["/topic-f"]), len(h.pushed["/topic-u"]))
	}
	if !strings.Contains(h.pushed["/topic-f"][0], "unknown: parameter count, license") {
		t.Fatalf("topic-f message = %q, want filtered unknown details", h.pushed["/topic-f"][0])
	}
	wantUnknownOnU := bothList && !unfilteredFirst
	if strings.Contains(h.pushed["/topic-u"][0], "unknown:") != wantUnknownOnU {
		t.Fatalf("topic-u message = %q, want unknown=%t", h.pushed["/topic-u"][0], wantUnknownOnU)
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

// Changing labels on an issue sink and priority on an ntfy sink in a mixed pending record
// renames both keys while preserving each sink's filtered or unfiltered retry rule.
func TestMixedPendingRenamedSinksKeepRule(t *testing.T) {
	for _, issueFiltered := range []bool{true, false} {
		t.Run(fmt.Sprintf("issue_filtered_%t", issueFiltered), func(t *testing.T) {
			checkMixedPendingRenamedSinks(t, issueFiltered)
		})
	}
}

type renamedMixedPendingFixture struct {
	cfg                          config.Config
	hub                          *fakeHub
	ntfyURL                      *url.URL
	gotPrios                     *[]string
	downNtfy                     *bool
	newKeys                      []string
	wantFiltered, wantUnfiltered string
}

func setupRenamedMixedPending(t *testing.T, issueFiltered bool) renamedMixedPendingFixture {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{
		{GitHubIssue: &config.GitHubIssueSink{Repo: "owner/consumer", Labels: []string{"old"}}},
		{Ntfy: &config.NtfySink{Topic: "topic-u", Priority: 3}},
	}
	hub := &fakeHub{models: "[" + model("a/0", "text-ranking", 1, apache) + "]"}
	var gotPrios []string
	downNtfy := false
	ntfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if downNtfy {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		gotPrios = append(gotPrios, r.Header.Get("Priority"))
	}))
	t.Cleanup(ntfy.Close)
	ntfyURL := mustParseURL(t, ntfy.URL)

	initSvc, _ := hubService(t, hub, cfg)
	initSvc.client.ntfyBaseURL = ntfyURL
	mustPass(t, initSvc)
	hub.issues, gotPrios = nil, nil

	oldKeys := sinkKeys(openSinks(initSvc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil))
	oldUnfiltered := oldKeys[1]
	if !issueFiltered {
		oldUnfiltered = oldKeys[0]
	}
	initSvc.state.MarkSeen("hf:a/r")
	initSvc.state.SetPending("hf:a/r", "rt", pendingDelivery{
		Sinks: oldKeys, Filtered: true, Unfiltered: []string{oldUnfiltered},
	})
	if err := initSvc.state.Save(); err != nil {
		t.Fatal(err)
	}
	cfg.ReleaseWatch.Routes[0].Sinks[0].GitHubIssue.Labels = []string{"new"}
	cfg.ReleaseWatch.Routes[0].Sinks[1].Ntfy.Priority = 5
	newKeys := sinkKeys(openSinks(initSvc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil))
	wantUnfiltered, wantFiltered := newKeys[1], newKeys[0]
	if !issueFiltered {
		wantUnfiltered, wantFiltered = newKeys[0], newKeys[1]
	}
	return renamedMixedPendingFixture{
		cfg: cfg, hub: hub, ntfyURL: ntfyURL, gotPrios: &gotPrios, downNtfy: &downNtfy,
		newKeys: newKeys, wantFiltered: wantFiltered, wantUnfiltered: wantUnfiltered,
	}
}

func checkMixedPendingRenamedSinks(t *testing.T, issueFiltered bool) {
	t.Helper()
	fx := setupRenamedMixedPending(t, issueFiltered)
	src := rerankSource()
	filtered := config.ReleaseWatchSource{HuggingFace: &src}
	unfiltered := config.ReleaseWatchSource{HuggingFaceOrg: "a"}

	fx.hub.models = `[{"id":"a/r","pipeline_tag":"text-ranking"}]`
	fx.hub.failIssues, *fx.downNtfy = true, true
	fx.cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{filtered}
	renameSvc, _ := hubService(t, fx.hub, fx.cfg)
	renameSvc.client.ntfyBaseURL = fx.ntfyURL
	mustFailPass(t, renameSvc)
	assertPendingMixedRecord(t, fx.cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", fx.newKeys, []string{fx.wantUnfiltered})

	fx.hub.failIssues, *fx.downNtfy = false, false
	fx.cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{unfiltered}
	unfilteredSvc, _ := hubService(t, fx.hub, fx.cfg)
	unfilteredSvc.client.ntfyBaseURL = fx.ntfyURL
	mustPass(t, unfilteredSvc)
	assertPendingRecord(t, fx.cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{fx.wantFiltered}, true)
	assertRenamedDeliverySplit(t, fx.hub, *fx.gotPrios, issueFiltered, false)

	fx.cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{filtered}
	filteredSvc, _ := hubService(t, fx.hub, fx.cfg)
	filteredSvc.client.ntfyBaseURL = fx.ntfyURL
	mustPass(t, filteredSvc)
	assertRenamedDeliverySplit(t, fx.hub, *fx.gotPrios, issueFiltered, true)
	checkSeenFile(t, fx.cfg, nil, []string{`"pending"`})
}

func assertRenamedDeliverySplit(t *testing.T, hub *fakeHub, gotPrios []string, issueFiltered, finished bool) {
	t.Helper()
	wantIssues, wantPrios := 1, []string{"5"}
	if !finished {
		if issueFiltered {
			wantIssues = 0
		} else {
			wantPrios = nil
		}
	}
	if len(hub.issues) != wantIssues || !slices.Equal(gotPrios, wantPrios) {
		t.Fatalf("finished=%t issueFiltered=%t: issues=%+v prios=%v, want %d issues and prios %v",
			finished, issueFiltered, hub.issues, gotPrios, wantIssues, wantPrios)
	}
	if wantIssues == 1 && !slices.Equal(hub.issues[0].Labels, []string{"new"}) {
		t.Fatalf("issue labels = %v, want [new]", hub.issues[0].Labels)
	}
}

// Removing a sink of either kind from a route drops and logs it once on a pass that may finish
// it, never on an unfiltered pass when the removed sink was filtered, and keeps Sinks, Filtered
// and Unfiltered consistent.
func TestMixedPendingRemovedSinkStaysConsistent(t *testing.T) {
	t.Run("unfiltered_sink_removed", checkMixedPendingRemovedUnfilteredSink)
	t.Run("filtered_sink_removed", checkMixedPendingRemovedFilteredSink)
}

func setupMixedPendingRemoval(t *testing.T) (*multiHFStandIn, config.Config, string, string) {
	t.Helper()
	h := newMultiHFStandIn(t)
	_, _, srcC := threeSharedSources()
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	cfg, keys := initMixedPendingRoute(t, h, []config.ReleaseWatchSource{unfilteredA}, "topic-f", "topic-u")
	topicFKey, topicUKey := keys[0], keys[1]
	cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, config.ReleaseWatchRoute{
		Name:    "keep-targets",
		Sources: []config.ReleaseWatchSource{srcC},
		Sinks:   slices.Clone(cfg.ReleaseWatch.Routes[0].Sinks),
	})
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)
	svc.state.MarkSeen("hf:a/r")
	svc.state.SetPending("hf:a/r", "rt", pendingDelivery{
		Sinks: []string{topicFKey, topicUKey}, Filtered: true, Unfiltered: []string{topicUKey},
	})
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}
	h.models["a"] = "[" + model("a/r", "text-ranking", 1, apache) + "]"
	h.models["b"] = h.models["a"]
	h.downSinks["/topic-f"] = true
	h.downSinks["/topic-u"] = true
	return h, cfg, topicFKey, topicUKey
}

func checkMixedPendingRemovedUnfilteredSink(t *testing.T) {
	h, cfg, topicFKey, topicUKey := setupMixedPendingRemoval(t)
	cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[:1]
	passSvc, stdout := h.service(t, cfg)
	mustPass(t, passSvc)
	wantDrop := fmt.Sprintf("release-watch: dropped the open delivery of hf:a/r to %s: route rt no longer has that sink\n", topicUKey)
	if strings.Count(stdout.String(), wantDrop) != 1 || strings.Contains(stdout.String(), topicFKey) {
		t.Fatalf("log = %s, want one %q and no %s", stdout, wantDrop, topicFKey)
	}
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topicFKey}, true)
	checkSeenFile(t, cfg, []string{`"filtered": true`}, []string{`"unfiltered"`})
}

func checkMixedPendingRemovedFilteredSink(t *testing.T) {
	h, cfg, topicFKey, topicUKey := setupMixedPendingRemoval(t)
	_, srcB, _ := threeSharedSources()
	cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[1:]
	unfilteredSvc, unfilteredLog := h.service(t, cfg)
	mustFailPass(t, unfilteredSvc)
	if strings.Contains(unfilteredLog.String(), "dropped the open delivery") {
		t.Fatalf("unfiltered pass dropped filtered sink: %s", unfilteredLog)
	}
	assertPendingMixedRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topicFKey, topicUKey}, []string{topicUKey})

	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{srcB}
	filteredSvc, filteredLog := h.service(t, cfg)
	mustFailPass(t, filteredSvc)
	wantDrop := fmt.Sprintf("release-watch: dropped the open delivery of hf:a/r to %s: route rt no longer has that sink\n", topicFKey)
	if strings.Count(filteredLog.String(), wantDrop) != 1 || strings.Contains(filteredLog.String(), topicUKey) {
		t.Fatalf("filtered pass log = %s, want one %q and no %s", filteredLog, wantDrop, topicUKey)
	}
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topicUKey}, false)
	checkSeenFile(t, cfg, []string{`"pending"`}, []string{`"filtered"`, `"unfiltered"`})
}

// A version 2 seen-set with filtered=true and two pending sinks keeps both sinks closed to an
// unfiltered source and lets a filtered source finish both once.
func TestVersionTwoFilteredTwoSinksBlocksUnfilteredSource(t *testing.T) {
	src := rerankSource()
	cfg := hubConfig(t, src)
	pushSinks(cfg, "topic-a", "topic-b")
	hub := &fakeHub{models: "[" + model("a/half", "text-ranking", 1, apache) + "]"}
	probe, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, probe, nil)
	keys := sinkKeys(openSinks(probe.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil))

	v2Bytes := []byte(fmt.Sprintf(
		"{\"version\":2,\"seen\":{\"hf:a/half\":\"2026-12-25T00:00:00Z\"},\"pending\":{\"hf:a/half\":{\"rt\":{\"sinks\":[%q,%q],\"filtered\":true}}}}\n",
		keys[0], keys[1],
	))
	if err := os.WriteFile(filepath.Join(cfg.ReleaseWatch.StateDir, SeenFileName), v2Bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{{HuggingFaceOrg: "a"}}
	unfilteredSvc, _ := hubService(t, hub, cfg)
	unfilteredSvc.client.ntfyBaseURL = probe.client.ntfyBaseURL
	clear(tries)
	mustPass(t, unfilteredSvc)
	if len(tries) != 0 {
		t.Fatalf("unfiltered deliveries on v2 filtered two-sink pending = %v, want none", tries)
	}
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/half", "rt", keys, true)

	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{{HuggingFace: &src}}
	filteredSvc, _ := hubService(t, hub, cfg)
	filteredSvc.client.ntfyBaseURL = probe.client.ntfyBaseURL
	mustPass(t, filteredSvc)
	if want := map[string]int{"/topic-a": 1, "/topic-b": 1}; !maps.Equal(tries, want) {
		t.Fatalf("filtered deliveries after v2 upgrade = %v, want %v", tries, want)
	}
	checkSeenFile(t, cfg, nil, []string{`"pending"`})
}

// An unfiltered key that is not in sinks causes no extra delivery and is absent after save.
func TestPendingUnfilteredKeyNotInSinksIsDropped(t *testing.T) {
	t.Run("beside_valid_unfiltered_sink", func(t *testing.T) { checkStrayUnfilteredKey(t, true) })
	t.Run("only_stray_unfiltered_key", func(t *testing.T) { checkStrayUnfilteredKey(t, false) })
}

func checkStrayUnfilteredKey(t *testing.T, withValidUnfiltered bool) {
	t.Helper()
	h := newMultiHFStandIn(t)
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	cfg, keys := initMixedPendingRoute(t, h, []config.ReleaseWatchSource{unfilteredA}, "topic-f", "topic-u", "topic-extra")
	topicFKey, topicUKey, extraKey := keys[0], keys[1], keys[2]
	targets := slices.Sorted(maps.Keys(h.destinationTargets(t, cfg)))

	sinksJSON := fmt.Sprintf("[%q]", topicFKey)
	unfilteredJSON := fmt.Sprintf("[%q]", extraKey)
	deliveredJSON := fmt.Sprintf("[%q,%q]", sinkKeyTarget(topicUKey), sinkKeyTarget(extraKey))
	if withValidUnfiltered {
		sinksJSON = fmt.Sprintf("[%q,%q]", topicFKey, topicUKey)
		unfilteredJSON = fmt.Sprintf("[%q,%q]", topicUKey, extraKey)
		deliveredJSON = fmt.Sprintf("[%q]", sinkKeyTarget(extraKey))
	}
	destParts := make([]string, 0, len(targets))
	for i := 0; i < len(targets); i++ {
		destParts = append(destParts, fmt.Sprintf("%q:{\"started\":true}", targets[i]))
	}
	raw := fmt.Sprintf(
		"{\"version\":3,\"seen\":{\"hf:a/r\":\"2026-12-26T00:00:00Z\"},\"delivered\":{\"hf:a/r\":%s},\"destinations\":{%s},\"pending\":{\"hf:a/r\":{\"rt\":{\"sinks\":%s,\"filtered\":true,\"unfiltered\":%s}}}}\n",
		deliveredJSON, strings.Join(destParts, ","), sinksJSON, unfilteredJSON,
	)
	if err := os.WriteFile(filepath.Join(cfg.ReleaseWatch.StateDir, SeenFileName), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	h.models["a"] = "[" + model("a/r", "text-ranking", 1, apache) + "]"
	if !withValidUnfiltered {
		h.models["a"] = "[" + model("a/new", "text-ranking", 1, apache) + "," + model("a/r", "text-ranking", 1, apache) + "]"
	}
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	wantU, wantNew := 0, 1
	if withValidUnfiltered {
		wantU, wantNew = 1, 0
	}
	if len(h.pushed["/topic-f"]) != wantNew || len(h.pushed["/topic-extra"]) != wantNew || len(h.pushed["/topic-u"]) != wantU+wantNew {
		t.Fatalf("pushes f=%d u=%d extra=%d, want %d, %d and %d",
			len(h.pushed["/topic-f"]), len(h.pushed["/topic-u"]), len(h.pushed["/topic-extra"]), wantNew, wantU+wantNew, wantNew)
	}
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", []string{topicFKey}, true)
	checkSeenFile(t, cfg, []string{`"filtered": true`}, []string{`"unfiltered"`, extraKey})
}

func (h *multiHFStandIn) destinationTargets(t *testing.T, cfg config.Config) map[string][]string {
	t.Helper()
	svc, _ := h.service(t, cfg)
	return svc.destinationSources()
}
