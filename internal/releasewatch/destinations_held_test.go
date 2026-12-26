package releasewatch

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

// twoHFStandIn serves two filtered Hugging Face sources independently (source A queries
// author=a, source B queries pipeline_tag=text-ranking) and records ntfy deliveries by path.
type twoHFStandIn struct {
	modelsA, modelsB string
	statusA, statusB int
	downTopics       map[string]bool
	tries            map[string]int
	pushed           map[string][]string
	srv              *httptest.Server
}

func newTwoHFStandIn(t *testing.T) *twoHFStandIn {
	t.Helper()
	h := &twoHFStandIn{
		modelsA:    "[]",
		modelsB:    "[]",
		downTopics: make(map[string]bool),
		tries:      make(map[string]int),
		pushed:     make(map[string][]string),
	}
	h.srv = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *twoHFStandIn) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/models" {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("author") == "a" {
			if h.statusA != 0 {
				w.WriteHeader(h.statusA)
				return
			}
			testWrite(w, h.modelsA)
			return
		}
		if h.statusB != 0 {
			w.WriteHeader(h.statusB)
			return
		}
		testWrite(w, h.modelsB)
		return
	}
	if r.Method == http.MethodPost {
		h.tries[r.URL.Path]++
		if h.downTopics[r.URL.Path] {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(r.Body); err != nil {
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		h.pushed[r.URL.Path] = append(h.pushed[r.URL.Path], buf.String())
		return
	}
	http.NotFound(w, r)
}

func (h *twoHFStandIn) service(t *testing.T, cfg config.Config) (*Service, *bytes.Buffer) {
	t.Helper()
	var stdout bytes.Buffer
	svc, err := NewService(cfg, ClientOptions{
		GitHubBase:      h.srv.URL,
		HuggingFaceBase: h.srv.URL,
		NtfyBase:        h.srv.URL,
		Stdout:          &stdout,
		LookupEnv:       func(string) (string, bool) { return "fake-token", true },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc, &stdout
}

func pairSources() (config.ReleaseWatchSource, config.ReleaseWatchSource) {
	srcA := config.HuggingFaceSource{Org: "a", Order: config.HuggingFaceOrderNewest}
	srcB := rerankSource()
	return config.ReleaseWatchSource{HuggingFace: &srcA}, config.ReleaseWatchSource{HuggingFace: &srcB}
}

func initWaitingDestinationWithSourceA(t *testing.T, h *twoHFStandIn) config.Config {
	t.Helper()
	srcA, srcB := pairSources()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "seed-topic"}}},
		}},
	}
	h.modelsA = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	// Switch to unstarted topic-d watched by both srcA and srcB, and start only srcA first.
	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{srcA, srcB}
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-d"}}}
	h.statusB = http.StatusServiceUnavailable
	svc, _ = h.service(t, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass with failing source B = nil, want error")
	}
	clear(h.tries)
	h.pushed = make(map[string][]string)
	return cfg
}

// A release that is due to an unstarted destination through an already-started source stays due
// when a second source later gives its start point and lists the same release.
func TestUnstartedDestinationKeepsReleasesFromStartedSource(t *testing.T) {
	t.Run("failed_only_sink_survives_second_source_start_and_reload", checkHeldAfterOnlySinkFails)
	t.Run("deferred_by_per_source_cap", checkHeldAfterPerSourceCapDeferral)
	t.Run("pending_after_other_sink_took_release", checkHeldWhenInPendingBesideOtherSink)
	t.Run("listed_by_second_source_only_not_filed", checkListedBySecondSourceOnlyNotFiled)
}

func checkHeldAfterOnlySinkFails(t *testing.T) {
	h := newTwoHFStandIn(t)
	cfg := initWaitingDestinationWithSourceA(t, h)

	// Source A lists new release a/r while the only sink fails and B is still down.
	h.modelsA = "[" + model("a/r", "text-ranking", 1, apache) + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downTopics["/topic-d"] = true
	svc, _ := h.service(t, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass with down sink = nil, want failure")
	}

	// Reload, let B start and list a/r while the sink is still down, then reload again and recover.
	h.statusB = 0
	h.modelsB = "[" + model("a/r", "text-ranking", 1, apache) + "]"
	svc, stdout := h.service(t, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass while sink still down on B start = nil, want failure")
	}
	if !strings.Contains(stdout.String(), "starts now: 1 releases of hf:text-ranking recorded as seen, nothing filed\n") {
		t.Fatalf("B start log = %s, want 1 release recorded", stdout)
	}

	h.downTopics["/topic-d"] = false
	clear(h.tries)
	h.pushed = make(map[string][]string)
	reloaded, _ := h.service(t, cfg)
	mustPass(t, reloaded)
	mustPass(t, reloaded)
	if len(h.pushed["/topic-d"]) != 1 || !strings.Contains(h.pushed["/topic-d"][0], "a/r") {
		t.Fatalf("deliveries to topic-d = %v, want [a/r] once", h.pushed["/topic-d"])
	}
}

func checkHeldAfterPerSourceCapDeferral(t *testing.T) {
	h := newTwoHFStandIn(t)
	cfg := initWaitingDestinationWithSourceA(t, h)
	cfg.ReleaseWatch.PerSourceCap = 1
	cfg.ReleaseWatch.MaxActionsPerRun = 1

	// A lists two new models (a/first delivered, a/r deferred by per_source_cap), B still down.
	h.modelsA = "[" + strings.Join([]string{
		model("a/r", "text-ranking", 1, apache),
		model("a/first", "text-ranking", 1, apache),
		model("a/0", "text-ranking", 1, apache),
	}, ",") + "]"
	svc, _ := h.service(t, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass with B down = nil, want failure")
	}
	if len(h.pushed["/topic-d"]) != 1 || !strings.Contains(h.pushed["/topic-d"][0], "a/first") {
		t.Fatalf("first capped pass pushes = %v, want [a/first]", h.pushed["/topic-d"])
	}

	// Reload with B ahead of A so B starts and lists a/r before A runs, then check single delivery.
	slices.Reverse(cfg.ReleaseWatch.Routes[0].Sources)
	h.statusB = 0
	h.modelsB = "[" + model("a/r", "text-ranking", 1, apache) + "]"
	reloaded, stdout := h.service(t, cfg)
	mustPass(t, reloaded)
	mustPass(t, reloaded)
	if !strings.Contains(stdout.String(), "starts now: 1 releases of hf:text-ranking recorded as seen, nothing filed\n") {
		t.Fatalf("B start log = %s, want 1 release recorded", stdout)
	}
	if len(h.pushed["/topic-d"]) != 2 || !strings.Contains(h.pushed["/topic-d"][1], "a/r") {
		t.Fatalf("pushes after cap deferral = %v, want [a/first, a/r]", h.pushed["/topic-d"])
	}
}

func checkHeldWhenInPendingBesideOtherSink(t *testing.T) {
	h := newTwoHFStandIn(t)
	srcA, srcB := pairSources()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{
			{Name: "route-a", Sources: []config.ReleaseWatchSource{srcA}, Sinks: []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-other"}}}},
		},
	}
	h.modelsA = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	// Add unstarted topic-d to route-a and a second route-b with srcB -> topic-d.
	cfg.ReleaseWatch.Routes[0].Sinks = append(cfg.ReleaseWatch.Routes[0].Sinks, config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-d"}})
	cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, config.ReleaseWatchRoute{
		Name: "route-b", Sources: []config.ReleaseWatchSource{srcB}, Sinks: []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-d"}}},
	})
	h.statusB = http.StatusServiceUnavailable
	svc, _ = h.service(t, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("start A pass = nil, want B failure")
	}

	// A lists a/r: topic-other takes it, topic-d fails and stays in pending.
	h.modelsA = "[" + model("a/r", "text-ranking", 1, apache) + "," + model("a/0", "text-ranking", 1, apache) + "]"
	h.downTopics["/topic-d"] = true
	svc, _ = h.service(t, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("pending pass = nil, want topic-d failure")
	}

	// Put route-b first so B starts before route-a retries pending; B lists a/r and b/only.
	slices.Reverse(cfg.ReleaseWatch.Routes)
	h.downTopics["/topic-d"] = false
	h.statusB = 0
	h.modelsB = "[" + model("a/r", "text-ranking", 1, apache) + "," + model("b/only", "text-ranking", 1, apache) + "]"
	h.pushed = make(map[string][]string)
	reloaded, stdout := h.service(t, cfg)
	mustPass(t, reloaded)
	mustPass(t, reloaded)

	target := reloaded.client.sinkServers().target(config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-d"}})
	wantLine := fmt.Sprintf("release-watch: destination %s starts now: 1 releases of hf:text-ranking recorded as seen, nothing filed\n", target)
	if strings.Count(stdout.String(), wantLine) != 1 {
		t.Fatalf("log = %s, want one %q (excluding open a/r from count)", stdout, wantLine)
	}
	if len(h.pushed["/topic-d"]) != 1 || !strings.Contains(h.pushed["/topic-d"][0], "a/r") {
		t.Fatalf("topic-d pushes = %v, want [a/r] once and no b/only", h.pushed["/topic-d"])
	}
}

func checkListedBySecondSourceOnlyNotFiled(t *testing.T) {
	h := newTwoHFStandIn(t)
	cfg := initWaitingDestinationWithSourceA(t, h)

	h.statusB = 0
	h.modelsB = "[" + model("b/only", "text-ranking", 1, apache) + "]"
	svc, stdout := h.service(t, cfg)
	mustPass(t, svc)
	mustPass(t, svc)
	if !strings.Contains(stdout.String(), "starts now: 1 releases of hf:text-ranking recorded as seen, nothing filed\n") {
		t.Fatalf("log = %s, want 1 release recorded on B start", stdout)
	}
	if len(h.tries) != 0 {
		t.Fatalf("tries for release listed by B only = %v, want %v", h.tries, map[string]int{})
	}
}

// When a new destination starts from source A and then from source B in one pass and both
// list the same release, both start lines count 1 release and nothing is filed.
func TestBothSourcesStartingInOnePassCountSharedRelease(t *testing.T) {
	h := newTwoHFStandIn(t)
	srcA, srcB := pairSources()
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "seed-topic"}}},
		}},
	}
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)

	shared := "[" + model("a/r", "text-ranking", 1, apache) + "]"
	h.modelsA, h.modelsB = shared, shared
	sources := []config.ReleaseWatchSource{srcA, srcB}
	cfg.ReleaseWatch.Routes[0].Sources = sources
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-d"}}}
	svc, stdout := h.service(t, cfg)
	mustPass(t, svc)
	mustPass(t, svc)

	target := svc.client.sinkServers().target(config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic-d"}})
	for i := 0; i < len(sources); i++ {
		wantLine := fmt.Sprintf("release-watch: destination %s starts now: 1 releases of %s recorded as seen, nothing filed\n",
			target, sourceIdentifier(sources[i]))
		if strings.Count(stdout.String(), wantLine) != 1 {
			t.Fatalf("log = %s, want one %q", stdout, wantLine)
		}
	}
	if len(h.tries) != 0 {
		t.Fatalf("tries when both sources start with same release = %v, want none", h.tries)
	}
}

// Changing the settings of source A after source B's start point held R for A promotes R to
// delivered so neither the changed source nor switching back files old releases.
func TestChangedSourceSettingsAfterHeldStartPointFilesNothingOld(t *testing.T) {
	h := newTwoHFStandIn(t)
	cfg := initWaitingDestinationWithSourceA(t, h)
	slices.Reverse(cfg.ReleaseWatch.Routes[0].Sources)

	rel := model("a/r", "text-ranking", 1, apache)
	h.statusA, h.statusB = http.StatusServiceUnavailable, 0
	h.modelsB = "[" + rel + "]"
	svc, _ := h.service(t, cfg)
	mustFailPass(t, svc)
	checkSeenFile(t, cfg, []string{`"started": true`, `"held"`, "hf:a/r"}, nil)

	// Change A's filter (index 1 after reverse), bring A up listing a/r: old held release is not filed.
	h.statusA = 0
	h.modelsA = "[" + rel + "," + model("a/0", "text-ranking", 1, apache) + "]"
	changedA := *cfg.ReleaseWatch.Routes[0].Sources[1].HuggingFace
	changedA.MaxParameters = 2000
	cfg.ReleaseWatch.Routes[0].Sources[1].HuggingFace = &changedA
	reloaded, _ := h.service(t, cfg)
	mustPass(t, reloaded)
	checkSeenFile(t, cfg, []string{`"delivered"`}, []string{`"held"`})
	if len(h.tries) != 0 {
		t.Fatalf("tries after changing A settings = %v, want none", h.tries)
	}

	// Even if A reverts to its original filter, a/r is now delivered and still not filed.
	origA := changedA
	origA.MaxParameters = 0
	cfg.ReleaseWatch.Routes[0].Sources[1].HuggingFace = &origA
	reverted, _ := h.service(t, cfg)
	mustPass(t, reverted)
	if len(h.tries) != 0 {
		t.Fatalf("tries after reverting A settings = %v, want none", h.tries)
	}
}

// Held entries survive save and reload, prune with their id on load and cap, leave with removed
// destinations, merge mixed-case GitHub targets on load, trim source keys, and clear on seed.
func TestHeldStateLifecycle(t *testing.T) {
	t.Run("save_reload_and_prune_with_id", checkHeldSaveReloadAndPrune)
	t.Run("removed_destination_clears_held", checkRemovedDestinationClearsHeld)
	t.Run("merge_mixed_case_and_drop_invalid", checkMergeAndCleanHeldOnLoad)
	t.Run("reconcile_source_trim", checkReconcileHeldSources)
	t.Run("seed_clears_held", checkSeedClearsHeld)
}

func checkHeldSaveReloadAndPrune(t *testing.T) {
	dir := writeSeenFile(t, `{"version":3,"seen":{"kept":"2026-12-25T00:00:00Z"},"held":{"kept":{"ntfy:d":["github:o/a"]},"orphan":{"ntfy:d":["github:o/a"]}}}`)
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.held["orphan"]; ok || !slices.Equal(st.held["kept"]["ntfy:d"], []string{"github:o/a"}) {
		t.Fatalf("held after load = %+v, want only kept", st.held)
	}

	st.seen["kept"] = "1970-01-01T00:00:00Z"
	fillSeen(st, MaxSeenRecords+1)
	st.setHeldLocked("hf:x/00001", "ntfy:d", []string{"github:o/a"})
	if err = st.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.held["kept"]; ok || !slices.Equal(reloaded.held["hf:x/00001"]["ntfy:d"], []string{"github:o/a"}) {
		t.Fatalf("held after cap prune and reload = %+v, want kept pruned and hf:x/00001 retained", reloaded.held)
	}
	reloaded.setPendingLocked("hf:x/00001", "rt", pendingDelivery{Sinks: []string{"ntfy:d@s"}})
	reloaded.TrimPending(0)
	if len(reloaded.held) != 0 || !reloaded.hasDeliveredLocked("hf:x/00001", "ntfy:d") {
		t.Fatalf("after TrimPending: held=%+v delivered=%v, want empty held and target delivered", reloaded.held, reloaded.delivered)
	}
}

func checkRemovedDestinationClearsHeld(t *testing.T) {
	h := newTwoHFStandIn(t)
	cfg := initWaitingDestinationWithSourceA(t, h)
	slices.Reverse(cfg.ReleaseWatch.Routes[0].Sources)
	rel := model("a/r", "text-ranking", 1, apache)
	h.statusA, h.statusB = http.StatusServiceUnavailable, 0
	h.modelsB = "[" + rel + "]"
	svc, _ := h.service(t, cfg)
	mustFailPass(t, svc)
	checkSeenFile(t, cfg, []string{`"held"`}, nil)

	noRoutes := cfg
	noRoutes.ReleaseWatch.Routes = nil
	idle, _ := h.service(t, noRoutes)
	mustPass(t, idle)
	checkSeenFile(t, cfg, []string{"hf:a/r"}, []string{`"held"`, `"delivered"`, `"destinations"`})
}

func checkMergeAndCleanHeldOnLoad(t *testing.T) {
	raw := `{
  "version": 3,
  "seen": {"r1": "2026-12-25T00:00:00Z", "r2": "2026-12-25T00:00:00Z"},
  "delivered": {"r1": ["github_issue:done/repo:SrvA"]},
  "held": {
    "r1": {
      "github_issue:Wait/Repo:SrvA": ["github:o/b", ""],
      "github_issue:wait/repo:SrvA": ["github:o/b", "github:o/a"],
      "github_issue:Done/Repo:SrvA": ["github:o/a"],
      "ntfy:empty": []
    },
    "r2": {"ntfy:empty": []}
  }
}`
	for i := 0; i < 8; i++ {
		st, err := LoadState(writeSeenFile(t, raw))
		if err != nil {
			t.Fatal(err)
		}
		got := st.held["r1"]
		if len(st.held) != 1 || len(got) != 1 || !slices.Equal(got["github_issue:wait/repo:SrvA"], []string{"github:o/a", "github:o/b"}) {
			t.Fatalf("loaded held = %+v, want only canonical wait/repo with [github:o/a github:o/b]", st.held)
		}
	}
}

func checkReconcileHeldSources(t *testing.T) {
	st := newState(t.TempDir())
	st.seen["r1"] = "2026-12-25T00:00:00Z"
	st.setHeldLocked("r1", "ntfy:d", []string{"github:o/a", "github:o/b"})

	if !st.reconcileHeldLocked(map[string][]string{"ntfy:d": {"github:o/a", "github:o/c"}}) {
		t.Fatal("partial trim reported unchanged")
	}
	if !slices.Equal(st.held["r1"]["ntfy:d"], []string{"github:o/a"}) || st.hasDeliveredLocked("r1", "ntfy:d") {
		t.Fatalf("after partial trim: held=%+v delivered=%v", st.held, st.delivered)
	}
	if !st.reconcileHeldLocked(map[string][]string{"ntfy:d": {"github:o/c"}}) {
		t.Fatal("empty trim reported unchanged")
	}
	if len(st.held) != 0 || !st.hasDeliveredLocked("r1", "ntfy:d") {
		t.Fatalf("after empty trim: held=%+v delivered=%v, want empty held and target delivered", st.held, st.delivered)
	}
}

func checkSeedClearsHeld(t *testing.T) {
	h := newTwoHFStandIn(t)
	cfg := initWaitingDestinationWithSourceA(t, h)
	slices.Reverse(cfg.ReleaseWatch.Routes[0].Sources)
	h.statusA, h.statusB = http.StatusServiceUnavailable, 0
	h.modelsB = "[" + model("a/r", "text-ranking", 1, apache) + "]"
	svc, _ := h.service(t, cfg)
	mustFailPass(t, svc)
	checkSeenFile(t, cfg, []string{`"held"`, "hf:a/r"}, nil)

	h.statusA = 0
	h.modelsA = "[" + model("a/r", "text-ranking", 1, apache) + "," + model("a/0", "text-ranking", 1, apache) + "]"
	seeder, _ := h.service(t, cfg)
	if err := seeder.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkSeenFile(t, cfg, []string{`"started": true`, `"delivered"`}, []string{`"held"`})
	clear(h.tries)
	after, _ := h.service(t, cfg)
	mustPass(t, after)
	if len(h.tries) != 0 {
		t.Fatalf("tries after seed cleared held = %v, want none", h.tries)
	}
}
