package releasewatch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

// A seen release that an unfiltered source lists and that reaches no sink is recorded as open
// for any source, not only for a filtered one.
func TestFailedFirstDeliveryFromUnfilteredSourceStaysOpenForAnySource(t *testing.T) {
	h := newMultiHFStandIn(t)
	unfilteredA := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	cfg, keys := initMixedPendingRoute(t, h, []config.ReleaseWatchSource{unfilteredA}, "topic-f", "topic-u")
	svc, _ := h.service(t, cfg)
	svc.state.MarkSeen("hf:a/r")
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}
	h.models["a"] = "[" + model("a/r", "text-ranking", 1, apache) + "]"
	h.downSinks["/topic-f"], h.downSinks["/topic-u"] = true, true
	down, _ := h.service(t, cfg)
	mustFailPass(t, down)
	assertPendingRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", keys, false)

	h.downSinks["/topic-f"], h.downSinks["/topic-u"] = false, false
	up, _ := h.service(t, cfg)
	mustPass(t, up)
	if len(h.pushed["/topic-f"]) != 1 || len(h.pushed["/topic-u"]) != 1 {
		t.Fatalf("pushes after recovery f=%d u=%d, want 1 and 1", len(h.pushed["/topic-f"]), len(h.pushed["/topic-u"]))
	}
}

func setupThreeSinkMixedPending(t *testing.T) (*multiHFStandIn, config.Config, []string) {
	t.Helper()
	h := newMultiHFStandIn(t)
	_, srcB, _ := threeSharedSources()
	cfg, keys := initMixedPendingRoute(t, h, []config.ReleaseWatchSource{srcB}, "topic-f", "topic-u", "topic-extra")
	svc, _ := h.service(t, cfg)
	svc.state.MarkSeen("hf:a/r")
	svc.state.SetPending("hf:a/r", "rt", pendingDelivery{
		Sinks: keys, Filtered: true, Unfiltered: keys[1:2],
	})
	if err := svc.state.Save(); err != nil {
		t.Fatal(err)
	}
	h.models["b"] = "[]"
	return h, cfg, keys
}

// When another route delivers to one destination of an open delivery, the destinations that are
// left keep their own rule.
func TestDeliveryOnAnotherRouteKeepsRulesOfRemainingSinks(t *testing.T) {
	h, cfg, keys := setupThreeSinkMixedPending(t)
	cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, config.ReleaseWatchRoute{
		Name:    "other",
		Sources: []config.ReleaseWatchSource{{HuggingFaceOrg: "a"}},
		Sinks:   slices.Clone(cfg.ReleaseWatch.Routes[0].Sinks[2:]),
	})
	h.models["a"] = "[" + model("a/r", "text-ranking", 1, apache) + "]"
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)
	if len(h.pushed["/topic-extra"]) != 1 {
		t.Fatalf("pushes to topic-extra = %d, want 1", len(h.pushed["/topic-extra"]))
	}
	assertPendingMixedRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", keys[:2], keys[1:2])
}

// When one destination of an open delivery leaves the configuration, the destinations that are
// left keep their own rule.
func TestRemovedDestinationKeepsRulesOfRemainingSinks(t *testing.T) {
	h, cfg, keys := setupThreeSinkMixedPending(t)
	cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[:2]
	svc, _ := h.service(t, cfg)
	mustPass(t, svc)
	assertPendingMixedRecord(t, cfg.ReleaseWatch.StateDir, "hf:a/r", "rt", keys[:2], keys[1:2])
}

// The list of sinks that any source may finish belongs to version 3 of the file. In a version 2
// file it is not read, so every sink of a filtered open delivery stays closed.
func TestUnfilteredListIsReadFromVersionThreeOnly(t *testing.T) {
	for _, version := range []int{pendingFileVersion, destinationsFileVersion} {
		t.Run(fmt.Sprintf("version_%d", version), func(t *testing.T) {
			dir := t.TempDir()
			raw := fmt.Sprintf(`{"version":%d,"seen":{"hf:a/r":"2026-12-26T00:00:00Z"},"pending":{"hf:a/r":{"rt":{"sinks":["ntfy:one","ntfy:two"],"filtered":true,"unfiltered":["ntfy:two"]}}}}`, version)
			if err := os.WriteFile(filepath.Join(dir, SeenFileName), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			state, err := LoadState(dir)
			if err != nil {
				t.Fatal(err)
			}
			want := pendingDelivery{Sinks: []string{"ntfy:one", "ntfy:two"}, Filtered: true}
			if version == destinationsFileVersion {
				want.Unfiltered = []string{"ntfy:two"}
			}
			if got := state.Pending("hf:a/r", "rt"); !pendingEqual(got, want) {
				t.Fatalf("pending = %+v, want %+v", got, want)
			}
		})
	}
}

// An open delivery is open to an item from an unfiltered source only when one of its sinks has
// no filter rule.
func TestPendingDeliveryOpen(t *testing.T) {
	sinks := []string{"one", "two"}
	tests := []struct {
		name                 string
		left                 pendingDelivery
		filtered, unfiltered bool
	}{
		{"empty", pendingDelivery{}, false, false},
		{"unfiltered", pendingDelivery{Sinks: sinks}, true, true},
		{"filtered", pendingDelivery{Sinks: sinks, Filtered: true}, true, false},
		{"mixed", pendingDelivery{Sinks: sinks, Filtered: true, Unfiltered: sinks[1:]}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filtered, unfiltered := tt.left.open(ReleaseItem{Filtered: true}), tt.left.open(ReleaseItem{})
			if filtered != tt.filtered || unfiltered != tt.unfiltered {
				t.Fatalf("open filtered=%t unfiltered=%t, want %t and %t", filtered, unfiltered, tt.filtered, tt.unfiltered)
			}
		})
	}
}

// A record names each sink once and two records that differ only in a rule are not equal.
func TestPendingRecordForm(t *testing.T) {
	left := pendingDelivery{Sinks: []string{"one", "two", "one", ""}, Filtered: true, Unfiltered: []string{"one"}}
	want := pendingDelivery{Sinks: []string{"one", "two"}, Filtered: true, Unfiltered: []string{"one"}}
	got := normalizePending(left)
	if !slices.Equal(got.Sinks, want.Sinks) || !slices.Equal(got.Unfiltered, want.Unfiltered) || !pendingEqual(got, want) {
		t.Fatalf("normalized = %+v, want %+v", got, want)
	}
	want.Unfiltered = []string{"two"}
	if pendingEqual(got, want) {
		t.Fatalf("%+v equals %+v, want a difference", got, want)
	}
}
