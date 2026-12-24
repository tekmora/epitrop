// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

// Package workflowguard checks rules every GitHub Actions workflow of this repository keeps.
package workflowguard

import (
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// pullRequestTypes are the events a pull request workflow runs on. The GitHub default leaves
// out ready_for_review, so a draft marked ready would keep the checks of its draft state.
var pullRequestTypes = []string{"opened", "synchronize", "reopened", "ready_for_review"}

// checkPullRequestTypes reports whether the workflow runs on pull requests, and an error
// when it does without naming every one of pullRequestTypes.
func checkPullRequestTypes(raw []byte) (bool, error) {
	var wf struct {
		On any `yaml:"on"`
	}
	if err := yaml.Load(raw, &wf); err != nil {
		return false, fmt.Errorf("decode workflow: %w", err)
	}
	var trigger any
	runs := false
	switch on := wf.On.(type) {
	case string:
		runs = on == "pull_request"
	case []any:
		runs = slices.Contains(on, any("pull_request"))
	case map[string]any:
		trigger, runs = on["pull_request"]
	default:
		return false, fmt.Errorf("on is %T, want an event, a list or a mapping", wf.On)
	}
	if !runs {
		return false, nil
	}
	spec, ok := trigger.(map[string]any)
	if !ok {
		return true, fmt.Errorf("pull_request names no types, want %v", pullRequestTypes)
	}
	types, ok := spec["types"].([]any)
	if !ok {
		return true, fmt.Errorf("pull_request names no types, want %v", pullRequestTypes)
	}
	for _, want := range pullRequestTypes {
		if !slices.Contains(types, any(want)) {
			return true, fmt.Errorf("pull_request types %v leave out %s", types, want)
		}
	}
	return true, nil
}

func TestPullRequestWorkflowsRunWhenADraftIsMarkedReady(t *testing.T) {
	dir := os.DirFS("../../.github/workflows")
	files, err := fs.Glob(dir, "*.y*ml")
	if err != nil {
		t.Fatal(err)
	}
	onPullRequest := 0
	for _, name := range files {
		raw, err := fs.ReadFile(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		runs, err := checkPullRequestTypes(raw)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if runs {
			onPullRequest++
		}
	}
	if onPullRequest == 0 {
		t.Fatalf("no pull request workflow among %d files: the check read nothing", len(files))
	}
}

func TestCheckPullRequestTypes(t *testing.T) {
	cases := []struct {
		name, yaml string
		runs       bool
		wantErr    string
	}{
		{"every type", "on:\n  pull_request:\n    types: [opened, synchronize, reopened, ready_for_review]\n", true, ""},
		{"another order and one more", "on:\n  pull_request:\n    types: [labeled, ready_for_review, reopened, synchronize, opened]\n", true, ""},
		{"no pull request", "on:\n  push:\n    branches: [main]\n", false, ""},
		{"no types", "on:\n  pull_request:\n    branches: [main]\n", true, "names no types"},
		{"empty trigger", "on:\n  pull_request:\n", true, "names no types"},
		{"ready_for_review left out", "on:\n  pull_request:\n    types: [opened, synchronize, reopened]\n", true, "leave out ready_for_review"},
		{"synchronize left out", "on:\n  pull_request:\n    types: [opened, reopened, ready_for_review]\n", true, "leave out synchronize"},
		{"one event", "on: push\n", false, ""},
		{"one event, pull request", "on: pull_request\n", true, "names no types"},
		{"list", "on: [push, workflow_dispatch]\n", false, ""},
		{"list with pull request", "on: [push, pull_request]\n", true, "names no types"},
		{"no trigger", "name: x\n", false, "want an event"},
		{"not yaml", "on: [", false, "decode workflow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runs, err := checkPullRequestTypes([]byte(tc.yaml))
			if runs != tc.runs {
				t.Errorf("runs on pull requests = %v, want %v", runs, tc.runs)
			}
			if tc.wantErr == "" && err != nil {
				t.Errorf("error = %v, want none", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("error = %v, want it to name %q", err, tc.wantErr)
			}
		})
	}
}
