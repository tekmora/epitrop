package supervisor

import (
	"errors"
	"io/fs"
	"path"
	"strings"
	"testing"
	"testing/fstest"
)

// countEventsFS counts the records of one type below fsys. The log keeps changing while it is
// read: a file or folder that is gone by the time the walk reaches it is skipped, and the
// records beside it still count. A record renamed into place during the walk can be missed, so
// a caller that waits for a count asks again. A missing root is an error.
func countEventsFS(fsys fs.FS, typ string) (int, error) {
	count := 0
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return ignoreVanished(name, walkErr)
		}
		if d.IsDir() {
			return nil
		}
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return ignoreVanished(name, err)
		}
		if strings.Contains(string(body), `"type":"`+typ+`"`) {
			count++
		}
		return nil
	})
	return count, err
}

func ignoreVanished(name string, err error) error {
	if name != "." && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// vanishingFS lists the entry gone and fails with err when it is opened.
type vanishingFS struct {
	files fstest.MapFS
	gone  string
	err   error
}

func (v vanishingFS) Open(name string) (fs.File, error) {
	if name == v.gone {
		return nil, &fs.PathError{Op: "open", Path: name, Err: v.err}
	}
	return v.files.Open(name)
}

func TestCountEventsFSKeepsCountingPastAVanishedEntry(t *testing.T) {
	started := &fstest.MapFile{Data: []byte(`{"type":"job.started"}`)}
	files := fstest.MapFS{
		"2026/a.json":     started,
		"2026/b.json.tmp": started,
		"2026/c.json":     started,
		"2026/d.json":     {Data: []byte(`{"type":"job.exited"}`)},
		"2027/e.json":     started,
	}
	cases := []struct {
		name, gone string
		err        error
		want       int
		wantErr    error
	}{
		{"nothing vanishes", "", nil, 4, nil},
		{"file", "2026/b.json.tmp", fs.ErrNotExist, 3, nil},
		{"folder", "2026", fs.ErrNotExist, 1, nil},
		{"root", ".", fs.ErrNotExist, 0, fs.ErrNotExist},
		{"unreadable file", "2026/b.json.tmp", fs.ErrPermission, 1, fs.ErrPermission},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.gone != "" && tc.gone != "." && !listed(t, files, tc.gone) {
				t.Fatalf("%s is not listed, so the walk never reaches it", tc.gone)
			}
			got, err := countEventsFS(vanishingFS{files: files, gone: tc.gone, err: tc.err}, "job.started")
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("countEventsFS() = %d, %v, want %d, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func listed(t *testing.T, files fstest.MapFS, name string) bool {
	t.Helper()
	entries, err := fs.ReadDir(files, path.Dir(name))
	if err != nil {
		t.Fatalf("ReadDir(%s) = %v, want nil", path.Dir(name), err)
	}
	for i := 0; i < len(entries); i++ {
		if entries[i].Name() == path.Base(name) {
			return true
		}
	}
	return false
}
