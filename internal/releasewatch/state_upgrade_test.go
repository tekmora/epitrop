package releasewatch

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

func readStateFileBytes(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS(dir), name)
	if err != nil {
		t.Fatalf("ReadFile(%s/%s) = %v", dir, name, err)
	}
	return data
}

// Upgrading from a version 1 seen-set backs up the exact bytes to release-watch-seen.json.v1,
// replaces an older backup of that name, marks every seen id delivered to all configured
// destinations so nothing is filed again, and delivers new releases afterwards.
func TestUpgradeFromVersionOneBacksUpAndRepeatsNothing(t *testing.T) {
	src := rerankSource()
	cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, false)
	dir := cfg.ReleaseWatch.StateDir
	v1Bytes := []byte("{\n  \"version\": 1,\n  \"seen\": {\n    \"hf:a/old\": \"2026-10-16T00:00:00Z\"\n  }\n}\n")
	if err := os.WriteFile(filepath.Join(dir, SeenFileName), v1Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, SeenFileName+".v1"), []byte("stale-backup"), 0o600); err != nil {
		t.Fatal(err)
	}

	hub := &fakeHub{models: "[" + model("a/old", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if len(tries) != 0 {
		t.Fatalf("deliveries on upgraded v1 seen id = %v, want none", tries)
	}
	if got := readStateFileBytes(t, dir, SeenFileName+".v1"); !bytes.Equal(got, v1Bytes) {
		t.Fatalf("backup .v1 = %q, want exact old bytes %q", got, v1Bytes)
	}
	checkSeenFile(t, cfg, []string{`"version": 3`, `"delivered"`, `"destinations"`}, nil)

	hub.models = "[" + model("a/new", "text-ranking", 1, apache) + "," + model("a/old", "text-ranking", 1, apache) + "]"
	mustPass(t, svc)
	if want := map[string]int{"/topic-a": 1, "/topic-b": 1}; !maps.Equal(tries, want) {
		t.Fatalf("deliveries for new item after v1 upgrade = %v, want %v", tries, want)
	}
	if got := readStateFileBytes(t, dir, SeenFileName+".v1"); !bytes.Equal(got, v1Bytes) {
		t.Fatalf("backup .v1 changed on later save = %q", got)
	}
}

// Upgrading from a version 2 seen-set backs up to release-watch-seen.json.v2, keeps open
// pending deliveries running for their missing sinks, and repeats nothing on other sinks or
// routes.
func TestUpgradeFromVersionTwoContinuesPendingAndBacksUp(t *testing.T) {
	src := rerankSource()
	cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, false)
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{
		{Ntfy: &config.NtfySink{Topic: "topic-a"}},
		{Ntfy: &config.NtfySink{Topic: "topic-missing"}},
	}
	hub := &fakeHub{models: "[" + model("a/half", "text-ranking", 1, apache) + "]"}
	probe, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, probe, nil)
	missingKey := openSinks(probe.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[1].key

	dir := cfg.ReleaseWatch.StateDir
	v2Bytes := []byte(fmt.Sprintf(
		"{\"version\":2,\"seen\":{\"hf:a/half\":\"2026-12-25T00:00:00Z\"},\"pending\":{\"hf:a/half\":{\"route-a\":{\"sinks\":[%q],\"filtered\":true}}}}\n",
		missingKey,
	))
	if err := os.WriteFile(filepath.Join(dir, SeenFileName), v2Bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	svc, _ := hubService(t, hub, cfg)
	svc.client.ntfyBaseURL = probe.client.ntfyBaseURL
	clear(tries)
	mustPass(t, svc)
	if want := map[string]int{"/topic-missing": 1}; !maps.Equal(tries, want) {
		t.Fatalf("deliveries on v2 upgrade = %v, want only the open pending sink %v", tries, want)
	}
	if got := readStateFileBytes(t, dir, SeenFileName+".v2"); !bytes.Equal(got, v2Bytes) {
		t.Fatalf("backup .v2 = %q, want exact old bytes %q", got, v2Bytes)
	}
	checkSeenFile(t, cfg, []string{`"version": 3`}, []string{`"pending"`})
}

// When writing the backup copy fails, saving fails before release-watch-seen.json is touched.
func TestFailedBackupCopyLeavesOldSeenFileUntouched(t *testing.T) {
	for _, ver := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", ver), func(t *testing.T) {
			cfg := hubConfig(t, rerankSource())
			dir := cfg.ReleaseWatch.StateDir
			oldBytes := []byte(fmt.Sprintf("{\"version\":%d,\"seen\":{\"hf:a/old\":\"2026-10-16T00:00:00Z\"}}\n", ver))
			if err := os.WriteFile(filepath.Join(dir, SeenFileName), oldBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			// A non-empty directory at the backup path fails atomicfile's rename while dir stays writable.
			blocker := filepath.Join(dir, fmt.Sprintf("%s.v%d", SeenFileName, ver))
			if err := os.MkdirAll(filepath.Join(blocker, "keep"), 0o700); err != nil {
				t.Fatal(err)
			}

			hub := &fakeHub{models: "[" + model("a/old", "text-ranking", 1, apache) + "]"}
			svc, _ := hubService(t, hub, cfg)
			if err := svc.RunPass(context.Background()); err == nil {
				t.Fatalf("RunPass with blocked .v%d backup = nil, want save error", ver)
			}
			if got := readStateFileBytes(t, dir, SeenFileName); !bytes.Equal(got, oldBytes) {
				t.Fatalf("seen-set after failed backup = %q, want untouched %q", got, oldBytes)
			}
		})
	}
}

// Giving up an open delivery by trimming past MaxPendingRecords or by seeding adds its target
// to delivered so a later pass does not deliver it as new.
func TestTrimmedAndSeededOpenDeliveriesAreNotDeliveredLater(t *testing.T) {
	t.Run("trimmed", checkTrimmedPendingNotDeliveredLater)
	t.Run("seeded", checkSeededPendingNotDeliveredLater)
}

func checkTrimmedPendingNotDeliveredLater(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-a", "topic-b")
	hub := &fakeHub{models: "[" + model("a/0", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/topic-b": true}
	topicServer(t, hub, svc, down)
	mustFailPass(t, svc)

	svc.state.seen["hf:a/0"] = "1970-01-01T00:00:00Z"
	fillSeen(svc.state, MaxPendingRecords+1)
	for i := 1; i <= MaxPendingRecords; i++ {
		svc.state.SetPending(fmt.Sprintf("hf:x/%05d", i), "rt", pendingDelivery{Sinks: []string{"ntfy:other"}})
	}
	hub.models = "[]"
	mustPass(t, svc)

	// Bring topic-b back and list hf:a/0 again after a restart: trimmed target must stay done.
	down["/topic-b"] = false
	hub.models = "[" + model("a/0", "text-ranking", 1, apache) + "]"
	restarted, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, restarted, down)
	mustPass(t, restarted)
	if len(tries) != 0 {
		t.Fatalf("deliveries after trim = %v, want none", tries)
	}
}

func checkSeededPendingNotDeliveredLater(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "topic-a", "topic-b")
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/topic-b": true}
	topicServer(t, hub, svc, down)
	mustFailPass(t, svc)

	// Add a brand-new destination before seed: seed marks all destinations delivered and started.
	pushSinks(cfg, "topic-a", "topic-b", "topic-c")
	seeder, log := hubService(t, hub, cfg)
	topicServer(t, hub, seeder, nil)
	if err := seeder.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "starts now") {
		t.Fatalf("seed log = %s, want no starts-now line during seed", log)
	}

	restarted, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, restarted, nil)
	mustPass(t, restarted)
	if len(tries) != 0 {
		t.Fatalf("deliveries after seed = %v, want none", tries)
	}
}

// LoadState drops delivered entries for ids absent from seen, and a save drops them together
// with the ids it prunes, while an id whose second route failed all sinks stays.
func TestDeliveredPrunedWithSeenOnLoadAndCap(t *testing.T) {
	checkDeliveredPrunedOnLoad(t)

	src := rerankSource()
	cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, false)
	hub := &fakeHub{models: "[" + model("a/guarded", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/topic-b": true}
	topicServer(t, hub, svc, down)
	mustFailPass(t, svc)

	svc.state.seen["hf:a/guarded"] = "1970-01-01T00:00:00Z"
	fillSeen(svc.state, MaxSeenRecords+1)
	svc.state.addDeliveredLocked("hf:x/00000", "ntfy:old")
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}
	// Loading prunes as well, so the running process is checked on its own.
	if got := svc.state.DeliveredTargets("hf:x/00000"); len(got) != 0 {
		t.Fatalf("DeliveredTargets of the pruned id after the save = %v, want empty", got)
	}
	loaded, err := LoadState(cfg.ReleaseWatch.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Has("hf:x/00000") || len(loaded.DeliveredTargets("hf:x/00000")) != 0 {
		t.Fatalf("pruned id hf:x/00000 still in seen or delivered")
	}
	if !loaded.Has("hf:a/guarded") || len(loaded.DeliveredTargets("hf:a/guarded")) != 1 {
		t.Fatalf("guarded id lost from seen or delivered during pruning")
	}
}

func checkDeliveredPrunedOnLoad(t *testing.T) {
	t.Helper()
	dir := writeSeenFile(t, `{"version":3,"seen":{"kept":"2026-12-25T00:00:00Z"},"delivered":{"kept":["ntfy:b","ntfy:a"],"removed":["ntfy:a"]}}`)
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.DeliveredTargets("removed"); len(got) != 0 {
		t.Fatalf("DeliveredTargets(removed) = %v, want empty", got)
	}
	if got, want := st.DeliveredTargets("kept"), []string{"ntfy:a", "ntfy:b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeliveredTargets(kept) = %v, want sorted %v", got, want)
	}
}

func TestWatchesSeenReadsVersionThree(t *testing.T) {
	dir := writeSeenFile(t, `{"version":3,"seen":{"github:o/r@v1":"2026-12-25T00:00:00Z"},"delivered":{"github:o/r@v1":["ntfy:abc"]},"destinations":{"ntfy:abc":{"started":true}}}`)
	seen, err := NewWatches(config.ReleaseWatchConfig{StateDir: dir}).Seen(context.Background())
	if err != nil {
		t.Fatalf("Seen(version 3) = %v, want nil", err)
	}
	if want := map[string]string{"github:o/r@v1": "2026-12-25T00:00:00Z"}; !maps.Equal(seen, want) {
		t.Fatalf("Seen(version 3) = %v, want %v", seen, want)
	}
}

// After a version 2 seen-set upgrades on the first pass, later passes of the same Service run
// version 3 reconciliation instead of upgrading again, so a release delivered on route 1 in
// pass 1 still reaches route 2's destination when route 2's source lists it in pass 2.
func TestUpgradeFromVersionTwoAdvancesLoadedVersionInProcess(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, srcB := pairSources()
	cfg := twoTopicRoutesConfig(t, srcA, false)
	cfg.ReleaseWatch.Routes[1].Sources = []config.ReleaseWatchSource{srcB}
	v2Bytes := []byte("{\"version\":2,\"seen\":{\"hf:a/old\":\"2026-12-25T00:00:00Z\"}}\n")
	if err := os.WriteFile(filepath.Join(cfg.ReleaseWatch.StateDir, SeenFileName), v2Bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	rel := model("a/r", "text-ranking", 1, apache)
	old := model("a/old", "text-ranking", 1, apache)
	h.models["a"] = "[" + rel + "," + old + "]"
	h.models["b"] = "[" + old + "]"
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)
	if len(h.pushed["/topic-a"]) != 1 || len(h.pushed["/topic-b"]) != 0 {
		t.Fatalf("pass 1 pushes = %v, want topic-a=1 and topic-b=0", h.pushed)
	}

	h.models["b"] = "[" + rel + "," + old + "]"
	mustPass(t, svc)
	if len(h.pushed["/topic-a"]) != 1 || len(h.pushed["/topic-b"]) != 1 {
		t.Fatalf("pass 2 pushes = %v, want topic-a=1 and topic-b=1", h.pushed)
	}

	mustPass(t, svc)
	if len(h.pushed["/topic-a"]) != 1 || len(h.pushed["/topic-b"]) != 1 {
		t.Fatalf("pass 3 pushes = %v, want no further deliveries", h.pushed)
	}
}
