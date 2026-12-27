package releasewatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

// A sink whose repository was corrected is another sink: the log names each delivery that is
// dropped with the old one, and the documented way back files the release at the new one.
func TestCorrectedSinkLogsWhatItDrops(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]", failIssues: true}
	svc, _ := hubService(t, hub, cfg)
	mustFailPass(t, svc)

	hub.failIssues = false
	cfg.ReleaseWatch.Routes[0].Sinks[0].GitHubIssue.Repo = "owner/corrected"
	svc, stdout := hubService(t, hub, cfg)
	mustPass(t, svc)
	for _, id := range []string{"hf:a/1", "hf:a/2"} {
		if line := "dropped the open delivery of " + id + " to github_issue:owner/consumer:"; strings.Count(stdout.String(), line) != 1 {
			t.Errorf("log = %s, want one line with %q", stdout, line)
		}
	}
	if len(hub.issues) != 0 {
		t.Errorf("%d issues, want none for the dropped deliveries", len(hub.issues))
	}
	checkSeenFile(t, cfg, []string{"hf:a/1", `"version": 3`}, []string{`"pending"`})
	stdout.Reset()
	mustPass(t, svc)
	if strings.Contains(stdout.String(), "dropped") {
		t.Errorf("log = %s, want the drop logged once", stdout)
	}

	delete(svc.state.seen, "hf:a/1")
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}
	svc, _ = hubService(t, hub, cfg)
	mustPass(t, svc)
	if len(hub.issues) != 1 || len(hub.pushes) != 3 {
		t.Errorf("%d issues and %d pushes, want 1 and 3 once a/1 left the seen-set", len(hub.issues), len(hub.pushes))
	}
}

// Removing an id from seen and the polled block from the file, as the architecture document
// says, makes the release new for every sink: also when the source has an interval and counts
// as polled, and while another sink still has an open delivery of it.
func TestIDRemovedFromTheFileIsNewForEverySink(t *testing.T) {
	for _, otherDown := range []bool{false, true} {
		t.Run(fmt.Sprintf("other sink down %t", otherDown), func(t *testing.T) {
			src := rerankSource()
			src.IntervalHours = 24
			cfg := hubConfig(t, src)
			pushSinks(cfg, "c", "a", "b")
			hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
			svc, _ := hubService(t, hub, cfg)
			topicServer(t, hub, svc, map[string]bool{"/a": true, "/b": true})
			mustFailPass(t, svc)

			pushSinks(cfg, "c", "a2", "b")
			svc, _ = hubService(t, hub, cfg)
			topicServer(t, hub, svc, map[string]bool{"/b": otherDown})
			if err := svc.RunPass(context.Background()); (err != nil) != otherDown {
				t.Fatalf("RunPass = %v, want an error only while a sink is down", err)
			}
			block := map[bool]string{false: "polled", true: "pending"}[otherDown]
			forgetInFile(t, cfg.ReleaseWatch.StateDir, "hf:a/m", block)

			svc, _ = hubService(t, hub, cfg)
			tries := topicServer(t, hub, svc, nil)
			mustPass(t, svc)
			if fmt.Sprint(tries) != "map[/a2:1 /b:1 /c:1]" {
				t.Errorf("deliveries = %v, want one to each sink", tries)
			}
		})
	}
}

// forgetInFile takes an id out of seen and drops the polled block, by editing the seen-set
// file, which has to hold the given block before.
func forgetInFile(t *testing.T, stateDir, id, block string) {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS(stateDir), SeenFileName)
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err = json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	seen, ok := file["seen"].(map[string]any)
	if !ok || seen[id] == nil || file[block] == nil {
		t.Fatalf("seen-set = %s, want %s in seen and a %s block", data, id, block)
	}
	delete(seen, id)
	delete(file, "polled")
	if data, err = json.Marshal(file); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(stateDir, SeenFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// With room for one delivery, a retry that only drops a removed sink leaves it to the next
// one, whichever comes first in the list.
func TestDropUsesNoRoomUnderTheCap(t *testing.T) {
	for _, dropped := range []string{"hf:a/1", "hf:a/2"} {
		cfg := hubConfig(t, rerankSource())
		cfg.ReleaseWatch.PerSourceCap = 1
		pushSinks(cfg, "gone", "b")
		hub := &fakeHub{models: "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]"}
		svc, stdout := hubService(t, hub, cfg)
		tries := topicServer(t, hub, svc, nil)
		keys := sinkKeys(openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil))
		pushSinks(cfg, "b")
		for _, id := range []string{"hf:a/1", "hf:a/2"} {
			svc.state.MarkSeen(id)
			left := keys[1:]
			if id == dropped {
				left = keys[:1]
				if err := markDelivered(svc.state, id, cfg.ReleaseWatch.Routes[0].Name, sinkKeyTarget(keys[1])); err != nil {
					t.Fatal(err)
				}
			}
			svc.state.SetPending(id, cfg.ReleaseWatch.Routes[0].Name, pendingDelivery{Sinks: left, Filtered: true})
		}
		mustPass(t, svc)
		if tries["/b"] != 1 {
			t.Errorf("%s dropped: deliveries = %v, want the other release at b:\n%s", dropped, tries, stdout)
		}
	}
}

// A retry by a filtered source keeps what the first delivery recorded: one an organization
// source started stays open to any source, one a filtered source started only to filtered ones.
func TestFilteredRetryKeepsWhoMayFinish(t *testing.T) {
	for _, filtered := range []bool{false, true} {
		cfg := hubConfig(t, rerankSource())
		pushSinks(cfg, "a", "b")
		route := cfg.ReleaseWatch.Routes[0]
		hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
		svc, _ := hubService(t, hub, cfg)
		topicServer(t, hub, svc, map[string]bool{"/b": true})
		svc.state.MarkSeen("hf:a/m")
		svc.state.SetPending("hf:a/m", route.Name, pendingDelivery{Sinks: sinkKeys(openSinks(svc.client.sinkServers(), route.Sinks, nil)), Filtered: filtered})
		mustFailPass(t, svc)
		if left := svc.state.Pending("hf:a/m", route.Name); len(left.Sinks) != 1 || left.Filtered != filtered {
			t.Errorf("left = %+v, want one sink and filtered %t", left, filtered)
		}
	}
}

// Of two missing sinks only the removed one is dropped, once also while the other stays down
// and the job restarts.
func TestRemovedSinkLeavesTheOtherOpen(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "c", "a", "b")
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/a": true, "/b": true}
	topicServer(t, hub, svc, down)
	mustFailPass(t, svc)

	pushSinks(cfg, "c", "b")
	for pass, want := range []int{1, 0} {
		next, stdout := hubService(t, hub, cfg)
		topicServer(t, hub, next, down)
		mustFailPass(t, next)
		if got := strings.Count(stdout.String(), "dropped the open delivery of hf:a/m to ntfy:"); got != want {
			t.Errorf("pass %d: %d dropped deliveries logged, want %d:\n%s", pass+1, got, want, stdout)
		}
	}
	svc, _ = hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/b"] != 1 || len(tries) != 1 {
		t.Errorf("tries = %v, want the open sink only", tries)
	}
}

// A drop that cannot be saved fails the pass: in saveAgain when the destination left every
// route, and in the route's delivery when another route still keeps the destination.
func TestUnsavedDropFailsThePass(t *testing.T) {
	for _, tc := range []struct {
		name     string
		keepDest bool
		wantErr  string
	}{
		{"destination_removed", false, "seen-set"},
		{"route_sink_removed", true, "delivery:hf:a/m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := hubConfig(t, rerankSource())
			twoSinks(cfg, false)
			hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: true}
			svc, _ := hubService(t, hub, cfg)
			mustFailPass(t, svc)
			cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[:1]
			if tc.keepDest {
				cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, config.ReleaseWatchRoute{
					Name: "keep", Sources: cfg.ReleaseWatch.Routes[0].Sources,
					Sinks: []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic"}}},
				})
			}
			svc, _ = hubService(t, hub, cfg)
			svc.state.stateDir = unwritableDir(t)
			if err := svc.RunPass(context.Background()); !strings.Contains(fmt.Sprint(err), tc.wantErr) {
				t.Errorf("RunPass = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// A pass that the throttle ends still tries to save again what an earlier save left out.
func TestThrottledPassSavesAgain(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{GitHubIssue: &config.GitHubIssueSink{Repo: "owner/consumer"}}}
	hub := &fakeHub{models: "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]", remaining: "1"}
	svc, stdout := hubService(t, hub, cfg)
	svc.state.stateDir = unwritableDir(t)
	err := svc.RunPass(context.Background())
	if !strings.Contains(stdout.String(), "stopped early by the rate-limit throttle") {
		t.Fatalf("log = %s, want a throttled pass", stdout)
	}
	if !strings.Contains(fmt.Sprint(err), "seen-set") {
		t.Errorf("RunPass = %v, want the second save tried and named", err)
	}
}

// An issue that exists already and a failed save is a failed delivery of that sink.
func TestExistingIssueReportsAFailedSave(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	hub := &fakeHub{listed: `[{"number":1,"body":"<!-- release-watch: hf:a/m -->"}]`}
	svc, _ := hubService(t, hub, cfg)
	svc.state.stateDir = unwritableDir(t)
	filed, err := deliverGitHubIssue(context.Background(), svc.client, svc.state, "rt", &config.GitHubIssueSink{Repo: "owner/consumer"}, ReleaseItem{ID: "hf:a/m"})
	if filed || !errors.Is(err, errUnsaved) {
		t.Errorf("deliverGitHubIssue = %t, %v, want false and the failed save", filed, err)
	}
}

// A failure at one source does not keep the next one from recording its poll.
func TestFailingSourceLeavesTheNextOneAlone(t *testing.T) {
	first, second := rerankSource(), rerankSource()
	first.IntervalHours, second.IntervalHours = 24, 24
	second.Org = "other"
	cfg := hubConfig(t, first)
	twoSinks(cfg, false)
	route := &cfg.ReleaseWatch.Routes[0]
	route.Sources = append(route.Sources, config.ReleaseWatchSource{HuggingFace: &second})
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: true}
	svc, stdout := hubService(t, hub, cfg)
	// The second source lists nothing, so only the first one has an open delivery.
	hub.onList = func() { hub.models = "[]" }
	mustFailPass(t, svc)
	hub.failPushes = false
	stdout.Reset()
	mustPass(t, svc)
	if !strings.Contains(stdout.String(), "; 1 sources not due") {
		t.Errorf("log = %s, want the second source not due", stdout)
	}
}

func TestModelFactsNameAnUnknownKind(t *testing.T) {
	if facts := modelFacts(filteredModelPayload{ID: "a/m"}); !strings.HasPrefix(facts, "kind: unknown\n") {
		t.Errorf("facts = %q, want the kind named as unknown", facts)
	}
}

func TestUnreadablePollTimeIsDue(t *testing.T) {
	state := newState(t.TempDir())
	now := time.Now()
	state.setPolled("bad", "yesterday")
	state.setPolled("good", now.Format(time.RFC3339))
	if !state.PollDue("bad", time.Hour, now.Add(time.Minute)) || state.PollDue("good", time.Hour, now.Add(time.Minute)) {
		t.Error("want the unreadable poll time due and the readable one not")
	}
}

// Removing a failed sink from a route while its destination stays configured on the route still
// ends and logs the open delivery on the next poll without deferring or keeping the source due.
func TestRemovedSecondSinkOfSameDestinationDropsOpenDelivery(t *testing.T) {
	h := newMultiHFStandIn(t)
	srcA, _, _ := threeSharedSources()
	srcA.HuggingFace.IntervalHours = 24
	cfg := config.Default()
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 1,
		Routes: []config.ReleaseWatchRoute{{
			Name:    "rt",
			Sources: []config.ReleaseWatchSource{srcA},
			Sinks: []config.ReleaseWatchSink{
				{Ntfy: &config.NtfySink{Topic: "topic-same", Priority: 3}},
				{Ntfy: &config.NtfySink{Topic: "topic-same", Priority: 5}},
			},
		}},
	}
	h.models["a"] = "[" + model("a/1", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-same@5"] = true

	svc, _ := h.service(t, cfg)
	droppedKey := openSinks(svc.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[1].key
	mustFailPass(t, svc)
	checkSeenFile(t, cfg, []string{`"pending"`}, []string{`"polled"`})

	cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[:1]
	h.downSinks["/topic-same@5"] = false
	reloaded, stdout := h.service(t, cfg)
	mustPass(t, reloaded)

	wantDrop := fmt.Sprintf("release-watch: dropped the open delivery of hf:a/1 to %s: route rt no longer has that sink\n", droppedKey)
	if strings.Count(stdout.String(), wantDrop) != 1 || strings.Contains(stdout.String(), "release-watch: deferred ") {
		t.Fatalf("log = %s, want one %q and no deferral", stdout, wantDrop)
	}
	checkSeenFile(t, cfg, []string{`"polled"`}, []string{`"pending"`})
}
