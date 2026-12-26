package releasewatch

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

// Removing a destination clears its delivery history while keeping seen: when it comes back
// while a release is unlisted and that release is listed again later, it gets the release once;
// when the release is still listed at the return, its new start point records it without filing.
func TestRemovedDestinationClearsDeliveryHistory(t *testing.T) {
	t.Run("unlisted_at_return_delivers_when_relisted", func(t *testing.T) {
		checkRemovedDestinationHistory(t, false)
	})
	t.Run("still_listed_at_return_files_nothing", func(t *testing.T) {
		checkRemovedDestinationHistory(t, true)
	})
}

func checkRemovedDestinationHistory(t *testing.T, listedAtReturn bool) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-keep")
	rel := "[" + model("a/1", "text-ranking", 1, apache) + "]"
	hub := &fakeHub{models: rel}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, nil)
	mustPass(t, svc)

	// Add topic-d so it gets a start point with hf:a/1, then remove every destination for one pass.
	pushSinks(cfg, "topic-d")
	svc, _ = hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if len(tries) != 0 {
		t.Fatalf("start-point pass tries = %v, want none", tries)
	}
	noRoutes := cfg
	noRoutes.ReleaseWatch.Routes = nil
	idle, _ := hubService(t, hub, noRoutes)
	topicServer(t, hub, idle, nil)
	mustPass(t, idle)
	checkSeenFile(t, cfg, []string{"hf:a/1"}, []string{`"delivered"`, `"destinations"`})

	if !listedAtReturn {
		hub.models = "[]"
	}
	returned, _ := hubService(t, hub, cfg)
	tries = topicServer(t, hub, returned, nil)
	mustPass(t, returned)
	if len(tries) != 0 {
		t.Fatalf("return pass tries = %v, want none", tries)
	}

	hub.models = rel
	mustPass(t, returned)
	want := map[string]int{}
	if !listedAtReturn {
		want = map[string]int{"/topic-d": 1}
	}
	if !maps.Equal(tries, want) {
		t.Fatalf("after relist tries = %v, want %v", tries, want)
	}
	clear(tries)
	reloaded, _ := hubService(t, hub, cfg)
	tries = topicServer(t, hub, reloaded, nil)
	mustPass(t, reloaded)
	if len(tries) != 0 {
		t.Fatalf("after reload tries = %v, want none", tries)
	}
}

// When saving a new destination's start point fails, later passes in the same process keep
// retrying the save before any delivery without adding newer releases to the start point, and
// once saving works again only the newer release is delivered, once.
func TestUnsavedStartPointBlocksLaterPassUntilSaved(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-old")
	hub := &fakeHub{models: "[" + model("a/1", "text-ranking", 1, apache) + "]"}
	seedSvc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, seedSvc, nil)
	mustPass(t, seedSvc)

	origDir := cfg.ReleaseWatch.StateDir
	pushSinks(cfg, "topic-new")
	svc, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	svc.state.stateDir = unwritableDir(t)

	mustFailPass(t, svc)
	if len(tries) != 0 {
		t.Fatalf("pass 1 tries with failed save = %v, want none", tries)
	}
	if err := svc.startDestinations(cfg.ReleaseWatch.Routes[0], config.ReleaseWatchSource{}, nil); err == nil {
		t.Fatalf("startDestinations with empty sourceKey while start is unsaved = nil, want save error")
	}

	hub.models = "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]"
	mustFailPass(t, svc)
	if len(tries) != 0 {
		t.Fatalf("pass 2 tries while start save still fails = %v, want none", tries)
	}

	svc.state.stateDir = origDir
	mustPass(t, svc)
	if want := map[string]int{"/topic-new": 1}; !maps.Equal(tries, want) {
		t.Fatalf("pass 3 tries after save recovers = %v, want %v", tries, want)
	}
	assertNoMoreDeliveriesAfterReload(t, hub, cfg, svc, tries)
}

func assertNoMoreDeliveriesAfterReload(t *testing.T, hub *fakeHub, cfg config.Config, svc *Service, tries map[string]int) {
	t.Helper()
	clear(tries)
	svc.state.stateDir = unwritableDir(t)
	mustPass(t, svc)
	svc.state.stateDir = cfg.ReleaseWatch.StateDir
	if len(tries) != 0 {
		t.Fatalf("pass 4 tries in same process = %v, want none", tries)
	}
	reloaded, _ := hubService(t, hub, cfg)
	tries = topicServer(t, hub, reloaded, nil)
	mustPass(t, reloaded)
	if len(tries) != 0 {
		t.Fatalf("pass 5 tries after reload = %v, want none", tries)
	}
}

// On a full seen-set whose entries all share the current second, a new destination's first poll
// listing one new id and one known id that sorts first keeps both ids after saving and files
// nothing, also after a reload and another pass.
func TestSameSecondFullSeenSetKeepsStartPointReleases(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-old")
	hub := &fakeHub{models: "[" + model("a/00000", "text-ranking", 1, apache) + "]"}
	initSvc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, initSvc, nil)
	mustPass(t, initSvc)

	nowSec := waitFreshSecond().Format(time.RFC3339)
	initSvc.state.seen["hf:a/00000"] = nowSec
	for i := 0; i < MaxSeenRecords-1; i++ {
		initSvc.state.seen[fmt.Sprintf("hf:x/%05d", i)] = nowSec
	}
	if err := initSvc.state.Save(); err != nil {
		t.Fatal(err)
	}

	pushSinks(cfg, "topic-new")
	hub.models = "[" + model("a/00001", "text-ranking", 1, apache) + "," + model("a/00000", "text-ranking", 1, apache) + "]"
	svc, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if len(tries) != 0 {
		t.Fatalf("start-point pass tries = %v, want none", tries)
	}
	assertSameSecondStartPointKept(t, cfg.ReleaseWatch.StateDir)

	reloaded, _ := hubService(t, hub, cfg)
	tries = topicServer(t, hub, reloaded, nil)
	mustPass(t, reloaded)
	if len(tries) != 0 {
		t.Fatalf("post-reload pass tries = %v, want none", tries)
	}
	assertSameSecondStartPointKept(t, cfg.ReleaseWatch.StateDir)
}

func waitFreshSecond() time.Time {
	now := time.Now().UTC()
	for i := 0; i < 40 && now.Nanosecond() > 750_000_000; i++ {
		time.Sleep(10 * time.Millisecond)
		now = time.Now().UTC()
	}
	return now
}

func assertSameSecondStartPointKept(t *testing.T, stateDir string) {
	t.Helper()
	loaded, err := LoadState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Count() != MaxSeenRecords || !loaded.Has("hf:a/00000") || !loaded.Has("hf:a/00001") {
		t.Fatalf("count=%d has(a/00000)=%t has(a/00001)=%t, want %d, true, true",
			loaded.Count(), loaded.Has("hf:a/00000"), loaded.Has("hf:a/00001"), MaxSeenRecords)
	}
}

// Watches.Seen reports the original first-seen timestamp of a known release before and after a
// new destination's start point and before and after watch seed.
func TestWatchesSeenKeepsFirstSeenTimeAcrossStartPointAndSeed(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-a")
	hub := &fakeHub{models: "[" + model("a/known", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, nil)
	mustPass(t, svc)

	const firstSeen = "2026-01-02T03:04:05Z"
	svc.state.seen["hf:a/known"] = firstSeen
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}
	watches := NewWatches(cfg.ReleaseWatch)
	assertWatchesSeenTime(t, watches, "before start point", "hf:a/known", firstSeen)

	pushSinks(cfg, "topic-a", "topic-b")
	svc, _ = hubService(t, hub, cfg)
	topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	assertWatchesSeenTime(t, watches, "after start point", "hf:a/known", firstSeen)

	seeder, _ := hubService(t, hub, cfg)
	topicServer(t, hub, seeder, nil)
	if err := seeder.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertWatchesSeenTime(t, watches, "after seed", "hf:a/known", firstSeen)
}

func assertWatchesSeenTime(t *testing.T, w Watches, stage, id, want string) {
	t.Helper()
	seen, err := w.Seen(context.Background())
	if err != nil {
		t.Fatalf("%s: Seen() = %v", stage, err)
	}
	if got := seen[id]; got != want {
		t.Fatalf("%s: Seen()[%q] = %q, want %q", stage, id, got, want)
	}
}

// Upgrading a version 2 seen-set drops pending sinks of unconfigured destinations with one log
// line each (sorted), delivers pending sinks of configured destinations, and sends nothing when
// the removed destination returns later with the release still listed.
func TestUpgradeFromVersionTwoDropsUnconfiguredPending(t *testing.T) {
	src := rerankSource()
	fullCfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, false)
	hub := &fakeHub{models: "[" + model("a/half", "text-ranking", 1, apache) + "]"}
	probe, _ := hubService(t, hub, fullCfg)
	tries := topicServer(t, hub, probe, nil)
	keptKey := openSinks(probe.client.sinkServers(), fullCfg.ReleaseWatch.Routes[0].Sinks, nil)[0].key
	goneKey := openSinks(probe.client.sinkServers(), fullCfg.ReleaseWatch.Routes[1].Sinks, nil)[0].key

	dir := fullCfg.ReleaseWatch.StateDir
	v2Bytes := []byte(fmt.Sprintf(
		"{\"version\":2,\"seen\":{\"hf:a/half\":\"2026-12-25T00:00:00Z\"},\"pending\":{\"hf:a/half\":{\"route-a\":{\"sinks\":[%q],\"filtered\":true},\"route-b\":{\"sinks\":[%q],\"filtered\":true}}}}\n",
		keptKey, goneKey,
	))
	if err := os.WriteFile(filepath.Join(dir, SeenFileName), v2Bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	upgradeCfg := fullCfg
	upgradeCfg.ReleaseWatch.Routes = slices.Clone(fullCfg.ReleaseWatch.Routes[:1])
	svc, stdout := hubService(t, hub, upgradeCfg)
	svc.client.ntfyBaseURL = probe.client.ntfyBaseURL
	clear(tries)
	mustPass(t, svc)

	wantDrop := fmt.Sprintf("release-watch: dropped the open delivery of hf:a/half to %s: route route-b no longer has that sink\n", goneKey)
	if strings.Count(stdout.String(), wantDrop) != 1 || strings.Contains(stdout.String(), keptKey) {
		t.Fatalf("upgrade log = %s, want one %q and no drop of %s", stdout, wantDrop, keptKey)
	}
	if want := map[string]int{"/topic-a": 1}; !maps.Equal(tries, want) {
		t.Fatalf("upgrade deliveries = %v, want %v", tries, want)
	}
	if got := readStateFileBytes(t, dir, SeenFileName+".v2"); !bytes.Equal(got, v2Bytes) {
		t.Fatalf("backup .v2 = %q, want %q", got, v2Bytes)
	}
	checkSeenFile(t, upgradeCfg, []string{`"version": 3`}, []string{`"pending"`})

	returned, _ := hubService(t, hub, fullCfg)
	returned.client.ntfyBaseURL = probe.client.ntfyBaseURL
	clear(tries)
	mustPass(t, returned)
	if len(tries) != 0 {
		t.Fatalf("deliveries when removed destination returns = %v, want none", tries)
	}
}

// Pruning orders each id by the later of seen and listed, prefers a valid listed entry on equal
// times, treats an unparsable listed time as absent, and drops listed entries missing from seen
// on both load and save.
func TestListedPruningAndTieBreak(t *testing.T) {
	t.Run("load_drops_orphan_listed", checkLoadDropsOrphanListed)
	t.Run("save_prunes_by_effective_time_and_tie_break", checkSavePrunesByListedTieBreak)
}

func checkLoadDropsOrphanListed(t *testing.T) {
	dir := writeSeenFile(t, `{"version":3,"seen":{"kept":"2026-12-26T12:00:00Z"},"listed":{"kept":"2026-12-26T12:00:00Z","orphan":"2026-12-26T12:00:00Z"}}`)
	loaded, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.listed["orphan"]; ok || loaded.listed["kept"] == "" {
		t.Fatalf("listed after load = %v, want only kept", loaded.listed)
	}
}

func checkSavePrunesByListedTieBreak(t *testing.T) {
	const same = "2026-12-26T12:00:00Z"
	st := newState(t.TempDir())
	for i := 0; i < MaxSeenRecords-1; i++ {
		st.seen[fmt.Sprintf("hf:x/%05d", i)] = same
	}
	st.seen["hf:a/equal-listed"] = same
	st.listed["hf:a/equal-listed"] = same
	st.seen["hf:a/later-seen"] = "2026-12-26T13:00:00Z"
	st.listed["hf:a/later-seen"] = "2026-12-26T11:00:00Z"
	st.seen["hf:a/bad-listed"] = same
	st.listed["hf:a/bad-listed"] = "not-a-timestamp"

	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	if !st.Has("hf:a/equal-listed") || !st.Has("hf:a/later-seen") || st.Has("hf:a/bad-listed") || st.Has("hf:x/00000") {
		t.Fatalf("after prune: equal=%t laterSeen=%t bad=%t x00000=%t, want true, true, false, false",
			st.Has("hf:a/equal-listed"), st.Has("hf:a/later-seen"), st.Has("hf:a/bad-listed"), st.Has("hf:x/00000"))
	}
	if _, ok := st.listed["hf:a/bad-listed"]; ok {
		t.Fatalf("listed still holds pruned id hf:a/bad-listed: %v", st.listed)
	}
}

// A listed timestamp written by a start point or seed survives saving and reloading, so a
// later prune over a full seen-set with equal seen times keeps that release even though its id
// sorts ahead of the unlisted entries.
func TestListedSurvivesSaveAndReloadForPruning(t *testing.T) {
	t.Run("start_point", func(t *testing.T) { checkListedSurvivesSaveAndReload(t, false) })
	t.Run("seed", func(t *testing.T) { checkListedSurvivesSaveAndReload(t, true) })
}

func checkListedSurvivesSaveAndReload(t *testing.T, useSeed bool) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-init")
	hub := &fakeHub{models: "[]"}
	initSvc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, initSvc, nil)
	mustPass(t, initSvc)

	hub.models = "[" + model("a/00000", "text-ranking", 1, apache) + "]"
	if useSeed {
		seeder, _ := hubService(t, hub, cfg)
		topicServer(t, hub, seeder, nil)
		if err := seeder.Seed(context.Background()); err != nil {
			t.Fatal(err)
		}
	} else {
		pushSinks(cfg, "topic-start")
		svc, _ := hubService(t, hub, cfg)
		tries := topicServer(t, hub, svc, nil)
		mustPass(t, svc)
		if len(tries) != 0 {
			t.Fatalf("start-point tries = %v, want none", tries)
		}
	}
	assertReloadedPruneKeepsListedRelease(t, cfg.ReleaseWatch.StateDir, "hf:a/00000")
}

func assertReloadedPruneKeepsListedRelease(t *testing.T, stateDir, id string) {
	t.Helper()
	reloaded, err := LoadState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	seenAt := reloaded.seen[id]
	if seenAt == "" {
		t.Fatalf("reloaded seen[%q] is empty", id)
	}
	for i := 0; i < MaxSeenRecords; i++ {
		reloaded.seen[fmt.Sprintf("hf:x/%05d", i)] = seenAt
	}
	if err = reloaded.Save(); err != nil {
		t.Fatal(err)
	}
	if reloaded.Count() != MaxSeenRecords || !reloaded.Has(id) || reloaded.Has("hf:x/00000") {
		t.Fatalf("after reload prune: count=%d has(%s)=%t has(hf:x/00000)=%t, want %d, true, false",
			reloaded.Count(), id, reloaded.Has(id), reloaded.Has("hf:x/00000"), MaxSeenRecords)
	}
}
