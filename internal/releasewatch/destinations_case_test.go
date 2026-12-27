package releasewatch

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

// issueCaseStandIn answers a GitHub release source and GitHub issue sink endpoints, recording
// the exact URL paths of issue searches and creations so tests can check configured case.
type issueCaseStandIn struct {
	releases    string
	failCreate  bool
	searchPaths []string
	postPaths   []string
	issues      []GitHubIssuePayload
	srv         *httptest.Server
}

func startIssueCaseStandIn(t *testing.T, releases string) *issueCaseStandIn {
	t.Helper()
	s := &issueCaseStandIn{releases: releases}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *issueCaseStandIn) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/up/src/releases":
		testWrite(w, s.releases)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues"):
		s.searchPaths = append(s.searchPaths, r.URL.Path)
		testWrite(w, "[]")
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues"):
		payload, ok := readIssuePayload(w, r)
		if !ok {
			return
		}
		s.postPaths = append(s.postPaths, r.URL.Path)
		if s.failCreate {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		s.issues = append(s.issues, payload)
		w.WriteHeader(http.StatusCreated)
		testWrite(w, `{"number":7}`)
	default:
		http.NotFound(w, r)
	}
}

func (s *issueCaseStandIn) service(t *testing.T, cfg config.Config) (*Service, *bytes.Buffer) {
	t.Helper()
	var stdout bytes.Buffer
	svc, err := NewService(cfg, ClientOptions{
		GitHubBase: s.srv.URL,
		Stdout:     &stdout,
		LookupEnv:  func(string) (string, bool) { return "fake-token", true },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc, &stdout
}

func twoIssueRoutesConfig(t *testing.T, repoA, repoB string, reverse bool) config.Config {
	t.Helper()
	src := config.ReleaseWatchSource{GitHub: "up/src"}
	cfg := config.Default()
	routes := []config.ReleaseWatchRoute{
		{
			Name:    "route-a",
			Sources: []config.ReleaseWatchSource{src},
			Sinks:   []config.ReleaseWatchSink{{GitHubIssue: &config.GitHubIssueSink{Repo: repoA}}},
		},
		{
			Name:    "route-b",
			Sources: []config.ReleaseWatchSource{src},
			Sinks:   []config.ReleaseWatchSink{{GitHubIssue: &config.GitHubIssueSink{Repo: repoB}}},
		},
	}
	if reverse {
		slices.Reverse(routes)
	}
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: routes,
	}
	return cfg
}

// Two routes naming one GitHub repository in different letter cases share one destination and
// file a release once in either route order, while GitHub requests and log lines keep the
// configured spelling of the route that filed.
func TestGitHubIssueTwoCaseSpellingsFileOnce(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse_%t", reverse), func(t *testing.T) {
			gh := startIssueCaseStandIn(t, `[{"tag_name":"v1.0.0"}]`)
			cfg := twoIssueRoutesConfig(t, "Org/Repo", "org/repo", reverse)
			firstRepo := cfg.ReleaseWatch.Routes[0].Sinks[0].GitHubIssue.Repo

			svc, stdout := gh.service(t, cfg)
			mustPass(t, svc)
			wantPath := "/repos/" + firstRepo + "/issues"
			if !slices.Equal(gh.postPaths, []string{wantPath}) || !slices.Equal(gh.searchPaths, []string{wantPath}) {
				t.Fatalf("search=%v post=%v, want [%s] once", gh.searchPaths, gh.postPaths, wantPath)
			}
			wantLog := fmt.Sprintf("release-watch: filed %s#7 for github:up/src@v1.0.0\n", firstRepo)
			if strings.Count(stdout.String(), wantLog) != 1 {
				t.Fatalf("log = %s, want one %q", stdout, wantLog)
			}
			checkSeenFile(t, cfg, []string{"github_issue:org/repo:"}, []string{"github_issue:Org/Repo:"})

			restarted, _ := gh.service(t, cfg)
			mustPass(t, restarted)
			if len(gh.postPaths) != 1 {
				t.Fatalf("posts after restart = %v, want still 1", gh.postPaths)
			}
		})
	}
}

// Changing the letter case of a GitHub issue repository on an existing state (including one read
// from pre-fix mixed-case keys) sets no new start point, files nothing old, and uses the new
// spelling for the next release.
func TestGitHubIssueCaseChangeLogsNoStartPointAndFilesNothingOld(t *testing.T) {
	gh := startIssueCaseStandIn(t, `[{"tag_name":"v1.0.0"}]`)
	cfg := twoIssueRoutesConfig(t, "Org/Repo", "org/repo", false)
	cfg.ReleaseWatch.Routes = cfg.ReleaseWatch.Routes[:1]

	svc, _ := gh.service(t, cfg)
	mustPass(t, svc)
	// Rewrite the saved v3 file with mixed-case target keys as an older build wrote them.
	raw := strings.ReplaceAll(seenFile(t, cfg), "github_issue:org/repo:", "github_issue:Org/Repo:")
	if err := os.WriteFile(filepath.Join(cfg.ReleaseWatch.StateDir, SeenFileName), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	gh.postPaths = nil
	cfg.ReleaseWatch.Routes[0].Sinks[0].GitHubIssue.Repo = "oRg/rEpO"
	svc, stdout := gh.service(t, cfg)
	mustPass(t, svc)
	if len(gh.postPaths) != 0 || strings.Contains(stdout.String(), "starts now:") {
		t.Fatalf("after case change: posts=%v, log=%s, want 0 posts and no start point", gh.postPaths, stdout)
	}

	gh.releases = `[{"tag_name":"v2.0.0"},{"tag_name":"v1.0.0"}]`
	svc, stdout = gh.service(t, cfg)
	mustPass(t, svc)
	if !slices.Equal(gh.postPaths, []string{"/repos/oRg/rEpO/issues"}) {
		t.Fatalf("posts on new release = %v, want [/repos/oRg/rEpO/issues]", gh.postPaths)
	}
	if !strings.Contains(stdout.String(), "release-watch: filed oRg/rEpO#7 for github:up/src@v2.0.0\n") {
		t.Fatalf("log = %s, want configured spelling oRg/rEpO", stdout)
	}
}

// A version 2 file with an open delivery under a mixed-case GitHub key survives upgrade, is
// retried once and delivered, and is not delivered again afterwards.
func TestVersionTwoMixedCaseOpenDeliverySurvivesUpgrade(t *testing.T) {
	for _, configuredRepo := range []string{"Org/Repo", "org/repo"} {
		t.Run(configuredRepo, func(t *testing.T) {
			gh := startIssueCaseStandIn(t, `[{"tag_name":"v1.0.0"}]`)
			cfg := twoIssueRoutesConfig(t, configuredRepo, "org/repo", false)
			cfg.ReleaseWatch.Routes = cfg.ReleaseWatch.Routes[:1]
			probe, _ := gh.service(t, cfg)
			canonKey := openSinks(probe.client.sinkServers(), cfg.ReleaseWatch.Routes[0].Sinks, nil)[0].key
			mixedKey := strings.Replace(canonKey, "github_issue:org/repo:", "github_issue:Org/Repo:", 1)

			v2Bytes := []byte(fmt.Sprintf(
				"{\"version\":2,\"seen\":{\"github:up/src@v1.0.0\":\"2026-12-25T00:00:00Z\"},\"pending\":{\"github:up/src@v1.0.0\":{\"route-a\":{\"sinks\":[%q]}}}}\n",
				mixedKey,
			))
			if err := os.WriteFile(filepath.Join(cfg.ReleaseWatch.StateDir, SeenFileName), v2Bytes, 0o600); err != nil {
				t.Fatal(err)
			}

			svc, stdout := gh.service(t, cfg)
			mustPass(t, svc)
			wantPath := "/repos/" + configuredRepo + "/issues"
			if !slices.Equal(gh.postPaths, []string{wantPath}) || strings.Contains(stdout.String(), "dropped the open delivery") {
				t.Fatalf("posts=%v, log=%s, want one retry to %s and no drop", gh.postPaths, stdout, wantPath)
			}
			if got := readStateFileBytes(t, cfg.ReleaseWatch.StateDir, SeenFileName+".v2"); !bytes.Equal(got, v2Bytes) {
				t.Fatalf("backup .v2 = %q, want exact old bytes %q", got, v2Bytes)
			}
			checkSeenFile(t, cfg, []string{`"version": 3`, "github_issue:org/repo:"}, []string{`"pending"`, "github_issue:Org/Repo:"})

			restarted, _ := gh.service(t, cfg)
			mustPass(t, restarted)
			if len(gh.postPaths) != 1 {
				t.Fatalf("posts after second pass = %v, want still 1", gh.postPaths)
			}
		})
	}
}

// When two case spellings of a GitHub target meet in a loaded state file, delivered is sorted
// and deduplicated, destinations keeps started if either entry is started (and merges sources
// otherwise), pending keeps each sink once, and settings behind "@" are never changed.
func TestLoadStateMergesMixedCaseGitHubTargets(t *testing.T) {
	for _, upperStarted := range []bool{true, false} {
		upperDest := `{"started":false,"sources":["github:o/a"]}`
		lowerDest := `{"started":true}`
		if upperStarted {
			upperDest, lowerDest = lowerDest, upperDest
		}
		raw := fmt.Sprintf(`{
  "version": 3,
  "seen": {"id1": "2026-12-25T00:00:00Z"},
  "delivered": {"id1": ["ntfy:z", "github_issue:Org/Repo:SrvA", "github_issue:org/repo:SrvA", "ntfy:A"]},
  "destinations": {
    "github_issue:Org/Repo:SrvA": %s,
    "github_issue:org/repo:SrvA": %s,
    "github_issue:Wait/Repo:SrvA": {"started": false, "sources": ["github:o/b"]},
    "github_issue:wait/repo:SrvA": {"started": false, "sources": ["github:o/a", "github:o/b"]},
    "ntfy:TopicCase": {"started": true}
  },
  "pending": {
    "id1": {
      "rt": {
        "sinks": [
          "github_issue:Org/Repo:SrvA@SetAbC#1",
          "github_issue:org/repo:SrvA@SetAbC#1",
          "ntfy:TopicCase@PriXyZ"
        ],
        "filtered": true
      }
    }
  }
}`, upperDest, lowerDest)
		// Run several loads so Go's randomized map order covers both merge orders.
		for i := 0; i < 8; i++ {
			assertMergedMixedCaseState(t, raw)
		}
	}
}

func assertMergedMixedCaseState(t *testing.T, raw string) {
	t.Helper()
	st, err := LoadState(writeSeenFile(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	wantDelivered := []string{"github_issue:org/repo:SrvA", "ntfy:A", "ntfy:z"}
	if got := st.DeliveredTargets("id1"); !slices.Equal(got, wantDelivered) {
		t.Fatalf("DeliveredTargets = %v, want %v", got, wantDelivered)
	}
	assertMergedDestinations(t, st)
	wantSinks := []string{"github_issue:org/repo:SrvA@SetAbC#1", "ntfy:TopicCase@PriXyZ"}
	if got := st.Pending("id1", "rt"); !got.Filtered || !slices.Equal(got.Sinks, wantSinks) {
		t.Fatalf("Pending = %+v, want sinks %v with settings untouched", got, wantSinks)
	}
}

func assertMergedDestinations(t *testing.T, st *State) {
	t.Helper()
	if got, ok := st.destinations["github_issue:org/repo:SrvA"]; !ok || !got.Started || len(got.Sources) != 0 || len(st.destinations) != 3 {
		t.Fatalf("started merged destination = %+v (ok=%t, all=%+v), want started with 3 total destinations", got, ok, st.destinations)
	}
	if got := st.destinations["github_issue:wait/repo:SrvA"]; got.Started || !slices.Equal(got.Sources, []string{"github:o/a", "github:o/b"}) {
		t.Fatalf("waiting merged destination = %+v, want merged sorted sources", got)
	}
}

// ntfy topics in different letter cases remain distinct destinations: two routes with "Topic"
// and "topic" both receive a release, and changing a topic's case on an existing state counts
// as a new destination.
func TestNtfyTopicsInTwoCasesStayTwoDestinations(t *testing.T) {
	src := rerankSource()
	cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, false)
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "Topic"}}}
	cfg.ReleaseWatch.Routes[1].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic"}}}

	hub := &fakeHub{models: "[" + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if want := map[string]int{"/Topic": 1, "/topic": 1}; !maps.Equal(tries, want) {
		t.Fatalf("two-case ntfy deliveries = %v, want %v", tries, want)
	}

	// Keep only "topic", then change its case to "TOPIC": must start fresh without filing old.
	cfg.ReleaseWatch.Routes = cfg.ReleaseWatch.Routes[1:]
	svc, _ = hubService(t, hub, cfg)
	topicServer(t, hub, svc, nil)
	mustPass(t, svc)

	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "TOPIC"}}}
	svc, stdout := hubService(t, hub, cfg)
	tries = topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if len(tries) != 0 || strings.Count(stdout.String(), "starts now: 1 releases") != 1 {
		t.Fatalf("case-changed ntfy topic: tries=%v, log=%s, want 0 tries and 1 start line", tries, stdout)
	}
}
