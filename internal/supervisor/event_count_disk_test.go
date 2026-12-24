//go:build linux

package supervisor

import (
	"os"
	"path/filepath"
	"testing"
)

// A link to a missing file is listed and gone when it is read, as a temporary file is that
// was renamed in between. The supervisor tests that hold countEvents are built
// on Linux only, so this one is too; countEventsFS is tested on every system.
func TestCountEventsKeepsCountingPastAVanishedFile(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "events")
	if err := os.Mkdir(events, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.json", "c.json"} {
		if err := os.WriteFile(filepath.Join(events, name), []byte(`{"type":"job.started"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("gone", filepath.Join(events, "b.json.tmp")); err != nil {
		t.Fatal(err)
	}
	if got := countEvents(t, dir, "job.started"); got != 2 {
		t.Fatalf("countEvents() = %d, want 2", got)
	}
}
