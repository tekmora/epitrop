package releasewatch

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// An open delivery belongs to the server it was meant for. The same topic or repository on
// another server does not get it, and the log names what is dropped.
func TestOpenDeliveryStaysWithItsServer(t *testing.T) {
	for _, kind := range []string{"ntfy", "github_issue"} {
		t.Run(kind, func(t *testing.T) {
			cfg := hubConfig(t, rerankSource())
			twoSinks(cfg, false)
			models := "[" + model("a/m", "text-ranking", 1, apache) + "]"
			hub := &fakeHub{models: models, failPushes: kind == "ntfy", failIssues: kind == "github_issue"}
			svc, _ := hubService(t, hub, cfg)
			mustFailPass(t, svc)

			hub.failPushes, hub.failIssues = false, false
			issues, pushes := len(hub.issues), len(hub.pushes)
			other := &fakeHub{models: models}
			server := httptest.NewServer(other)
			t.Cleanup(server.Close)
			svc, stdout := hubService(t, hub, cfg)
			if kind == "ntfy" {
				svc.client.ntfyBaseURL = mustParseURL(t, server.URL)
			} else {
				svc.client.gitHubBaseURL = mustParseURL(t, server.URL)
			}
			mustPass(t, svc)
			if len(other.issues)+len(other.pushes) != 0 || len(hub.issues) != issues || len(hub.pushes) != pushes {
				t.Errorf("other server got %d issues and %d pushes, first one has %d and %d, want nothing sent", len(other.issues), len(other.pushes), len(hub.issues), len(hub.pushes))
			}
			if line := "dropped the open delivery of hf:a/m to " + kind + ":"; strings.Count(stdout.String(), line) != 1 {
				t.Errorf("log = %s, want one line with %q", stdout, line)
			}
			checkSeenFile(t, cfg, []string{"hf:a/m", `"version": 1`}, []string{`"pending"`})
		})
	}
}

// Another spelling of the same address keeps the open delivery; another address does not.
func TestSinkTargetNamesTheServer(t *testing.T) {
	const base = "https://ntfy.example/push"
	targets := func(raw string) [2]string {
		servers := (&Client{gitHubBaseURL: mustParseURL(t, raw), ntfyBaseURL: mustParseURL(t, raw)}).sinkServers()
		return [2]string{
			servers.target(config.ReleaseWatchSink{GitHubIssue: &config.GitHubIssueSink{Repo: "o/a"}}),
			servers.target(config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "t"}}),
		}
	}
	want := targets(base)
	for raw, same := range map[string]bool{
		"https://ntfy.example/push/":     true,
		"HTTPS://NTFY.example/push":      true,
		"https://u:p@ntfy.example/push":  true,
		"http://ntfy.example/push":       false,
		"https://ntfy.example:8443/push": false,
		"https://other.example/push":     false,
		"https://ntfy.example/Push":      false,
		"https://ntfy.example":           false,
	} {
		got := targets(raw)
		for i := range got {
			if (got[i] == want[i]) != same {
				t.Errorf("%s: target %s, for %s it is %s; want the same: %t", raw, got[i], base, want[i], same)
			}
		}
	}
}
