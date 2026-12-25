package releasewatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		if line := "dropped the open delivery of " + id + " to github_issue:owner/consumer: route "; strings.Count(stdout.String(), line) != 1 {
			t.Errorf("log = %s, want one line with %q", stdout, line)
		}
	}
	if len(hub.issues) != 0 {
		t.Errorf("%d issues, want none for the dropped deliveries", len(hub.issues))
	}
	checkSeenFile(t, cfg, []string{"hf:a/1", `"version": 1`}, []string{`"pending"`})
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

// Removing an id from seen in the file, as the architecture document says, makes the release new
// for every sink, also while another sink still has an open delivery of it.
func TestIDRemovedFromTheFileIsNewForEverySink(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "c", "a", "b")
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/a": true, "/b": true}
	topicServer(t, svc, down)
	mustFailPass(t, svc)
	pushSinks(cfg, "c", "a2", "b")
	svc, _ = hubService(t, hub, cfg)
	topicServer(t, svc, down)
	mustFailPass(t, svc)

	path := filepath.Join(cfg.ReleaseWatch.StateDir, SeenFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err = json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if file["pending"] == nil {
		t.Fatalf("seen-set = %s, want an open delivery", data)
	}
	file["seen"] = map[string]string{}
	if data, err = json.Marshal(file); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	svc, _ = hubService(t, hub, cfg)
	tries := topicServer(t, svc, nil)
	mustPass(t, svc)
	if fmt.Sprint(tries) != "map[/a2:1 /b:1 /c:1]" {
		t.Errorf("deliveries = %v, want one to each sink", tries)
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
	topicServer(t, svc, down)
	mustFailPass(t, svc)

	pushSinks(cfg, "c", "b")
	for pass, want := range []int{1, 0} {
		next, stdout := hubService(t, hub, cfg)
		topicServer(t, next, down)
		mustFailPass(t, next)
		if got := strings.Count(stdout.String(), "dropped the open delivery of hf:a/m to ntfy:"); got != want {
			t.Errorf("pass %d: %d dropped deliveries logged, want %d:\n%s", pass+1, got, want, stdout)
		}
	}
	svc, _ = hubService(t, hub, cfg)
	tries := topicServer(t, svc, nil)
	mustPass(t, svc)
	if tries["/b"] != 1 || len(tries) != 1 {
		t.Errorf("tries = %v, want the open sink only", tries)
	}
}

// A drop that cannot be saved fails the delivery instead of passing without a trace.
func TestUnsavedDropFailsThePass(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: true}
	svc, _ := hubService(t, hub, cfg)
	mustFailPass(t, svc)
	cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[:1]
	svc, _ = hubService(t, hub, cfg)
	svc.state.stateDir = unwritableDir(t)
	if err := svc.RunPass(context.Background()); !strings.Contains(fmt.Sprint(err), "delivery:hf:a/m") {
		t.Errorf("RunPass = %v, want the failed save", err)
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
	filed, err := DeliverGitHubIssue(context.Background(), svc.client, svc.state, &config.GitHubIssueSink{Repo: "owner/consumer"}, ReleaseItem{ID: "hf:a/m"})
	if filed || !errors.Is(err, errUnsaved) {
		t.Errorf("DeliverGitHubIssue = %t, %v, want false and the failed save", filed, err)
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
