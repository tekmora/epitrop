// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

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

// requiredChecks are the checks the ruleset of main requires. A merge queue waits for each of
// them on a merge group, so a workflow without that event would hold the queue until it times out.
var requiredChecks = []string{"go", "Go API Compatibility", "Documentation Governance", "REUSE lint"}

// The conditions a step of a required check may have. onDraft is for the step that stops on a
// draft pull request only. A merge group has no pull request, so notOnDraft runs there.
const (
	onDraft    = "github.event.pull_request.draft == true"
	notOnDraft = "github.event.pull_request.draft != true"
)

// rangeBase is where a step takes the start of its commit range from: github.event.before is
// empty on a merge group.
const rangeBase = "${{ github.event.merge_group.base_sha || github.event.before }}"

type guardedStep struct {
	Name            string            `yaml:"name"`
	If              any               `yaml:"if"`
	ContinueOnError any               `yaml:"continue-on-error"`
	Env             map[string]string `yaml:"env"`
	Run             string            `yaml:"run"`
}

type guardedJob struct {
	Name            string        `yaml:"name"`
	If              any           `yaml:"if"`
	Needs           any           `yaml:"needs"`
	Strategy        any           `yaml:"strategy"`
	Uses            string        `yaml:"uses"`
	ContinueOnError any           `yaml:"continue-on-error"`
	Steps           []guardedStep `yaml:"steps"`
}

// checkMergeGroup returns the required checks the workflow reports, and an error when one of
// them would not decide on every merge group.
func checkMergeGroup(raw []byte) ([]string, error) {
	var wf struct {
		On   any                   `yaml:"on"`
		Jobs map[string]guardedJob `yaml:"jobs"`
	}
	if err := yaml.Load(raw, &wf); err != nil {
		return nil, fmt.Errorf("decode workflow: %w", err)
	}
	var found []string
	for id, job := range wf.Jobs {
		name := job.Name
		if name == "" {
			name = id
		}
		if !slices.Contains(requiredChecks, name) {
			continue
		}
		found = append(found, name)
		if err := checkRequiredJob(job); err != nil {
			return found, fmt.Errorf("%s: %w", name, err)
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	return found, checkMergeGroupTrigger(wf.On)
}

// checkMergeGroupTrigger refuses a workflow that does not run on every merge group.
func checkMergeGroupTrigger(on any) error {
	runs := false
	switch on := on.(type) {
	case string:
		runs = on == "merge_group"
	case []any:
		runs = slices.Contains(on, any("merge_group"))
	case map[string]any:
		var filters any
		// checks_requested is the event of a new group, and naming it changes nothing.
		if filters, runs = on["merge_group"]; filters != nil && fmt.Sprint(filters) != "map[types:[checks_requested]]" {
			return fmt.Errorf("merge_group has filters %v, want none", filters)
		}
	}
	if !runs {
		return fmt.Errorf("a required check does not run on merge_group")
	}
	return nil
}

// checkRequiredJob refuses a job that GitHub would report under another name, or that could
// pass without its steps: a skipped job counts as passed.
func checkRequiredJob(job guardedJob) error {
	switch {
	case job.If != nil:
		return fmt.Errorf("the job has a condition, and a skipped job counts as passed")
	case job.Needs != nil:
		return fmt.Errorf("the job needs another one, and is skipped when that fails")
	case job.Strategy != nil:
		return fmt.Errorf("the job has a strategy, which changes the name of the check")
	case job.Uses != "":
		return fmt.Errorf("the job calls a workflow, which changes the name of the check")
	case job.ContinueOnError != nil:
		return fmt.Errorf("the job sets continue-on-error")
	}
	for _, step := range job.Steps {
		if err := checkRequiredStep(step); err != nil {
			return fmt.Errorf("step %q %w", step.Name, err)
		}
	}
	return nil
}

// checkRequiredStep refuses a step whose condition or continue-on-error would let the check
// pass without it, and one that takes a commit range from the push event only. It does not
// judge what a script does.
func checkRequiredStep(step guardedStep) error {
	switch {
	case !conditionAllowed(step):
		return fmt.Errorf("has the condition %v", step.If)
	case step.ContinueOnError != nil:
		return fmt.Errorf("sets continue-on-error")
	case strings.Contains(step.Run, "github.event.") || strings.Contains(step.Run, "github.event["):
		return fmt.Errorf("reads the event in its script, want it in env")
	}
	for key, value := range step.Env {
		if value != rangeBase && (key == "PUSH_BEFORE" || strings.Contains(value, "github.event.before")) {
			return fmt.Errorf("starts its commit range at %s, want %s", value, rangeBase)
		}
	}
	return nil
}

// conditionAllowed reports whether a merge group and a pull request that is ready run the step,
// or it is the one that fails the check on a draft.
func conditionAllowed(step guardedStep) bool {
	if step.If == nil {
		return true
	}
	condition := strings.TrimSpace(fmt.Sprint(step.If))
	if inner, ok := strings.CutPrefix(condition, "${{"); ok {
		condition = strings.TrimSpace(strings.TrimSuffix(inner, "}}"))
	}
	return condition == notOnDraft || condition == onDraft && strings.HasSuffix(strings.TrimSpace(step.Run), "\nexit 1")
}

// withoutComments returns the lines of a script that are not comments.
func withoutComments(script string) string {
	return strings.Join(slices.DeleteFunc(strings.Split(script, "\n"), func(line string) bool {
		return strings.HasPrefix(strings.TrimSpace(line), "#")
	}), "\n")
}

func TestRequiredChecksRunOnMergeGroups(t *testing.T) {
	dir := os.DirFS("../../.github/workflows")
	files, err := fs.Glob(dir, "*.y*ml")
	if err != nil {
		t.Fatal(err)
	}
	var reported []string
	for _, name := range files {
		raw, err := fs.ReadFile(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		found, err := checkMergeGroup(raw)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		reported = append(reported, found...)
	}
	slices.Sort(reported)
	want := slices.Sorted(slices.Values(requiredChecks))
	if !slices.Equal(reported, want) {
		t.Errorf("workflows report the required checks %q, want each once: %q", reported, want)
	}
}

// TestCommitRangeStepsNameTheirBase pins the two steps of ci.yml that read a commit range:
// without PUSH_BEFORE in their env, checkRequiredStep has nothing to compare. Each uses the
// base once and refuses an empty one there.
func TestCommitRangeStepsNameTheirBase(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]guardedJob `yaml:"jobs"`
	}
	if err := yaml.Load(raw, &wf); err != nil {
		t.Fatal(err)
	}
	ranges := 0
	for _, step := range wf.Jobs["go"].Steps {
		script := withoutComments(step.Run)
		if strings.Contains(script, "${PUSH_BEFORE:?no base commit}") && strings.Count(script, "PUSH_BEFORE") == 1 && step.Env["PUSH_BEFORE"] == rangeBase {
			ranges++
		}
	}
	if ranges != 2 {
		t.Errorf("%d steps of ci.yml read a commit range from %s and refuse an empty one, want 2", ranges, rangeBase)
	}
}

func TestCheckMergeGroup(t *testing.T) {
	const mg = "on:\n  merge_group:\n"
	const job = "jobs:\n  go:\n"
	goJob := []string{"go"}
	cases := []struct {
		name, yaml string
		found      []string
		wantErr    string
	}{
		{"trigger and base", mg + job + "    steps:\n      - env:\n          PUSH_BEFORE: " + rangeBase + "\n", goJob, ""},
		{"one event", "on: merge_group\n" + job + "    steps: []\n", goJob, ""},
		{"list", "'on': [push, merge_group]\n" + job + "    steps: []\n", goJob, ""},
		{"draft steps", mg + job + "    steps:\n      - if: github.event.pull_request.draft == true\n        run: |\n          echo draft\n          exit 1\n      - if: github.event.pull_request.draft != true\n      - if: ${{ github.event.pull_request.draft != true }}\n", goJob, ""},
		{"default type", "on:\n  merge_group:\n    types: [checks_requested]\n" + job + "    steps: []\n", goJob, ""},
		{"event name in a script", mg + job + "    steps:\n      - run: echo ${{ github.event_name }}\n", goJob, ""},
		{"draft condition turned round", mg + job + "    steps:\n      - if: github.event.pull_request.draft == true\n        run: make lint\n", goJob, "has the condition"},
		{"action on a draft only", mg + job + "    steps:\n      - if: github.event.pull_request.draft == true\n        uses: a/b@v1\n", goJob, "has the condition"},
		{"push base in another name", mg + job + "    steps:\n      - env:\n          BASE: ${{ github.event.before }}\n", goJob, "starts its commit range at"},
		{"comment names the push base", mg + "# github.event.before\n" + job + "    steps: []\n", goJob, ""},
		{"no required check", "on: workflow_dispatch\njobs:\n  build:\n    if: false\n", nil, ""},
		{"named job hides its id", "on: [push]\njobs:\n  go:\n    name: other\n", nil, ""},
		{"no trigger", "on:\n  push:\n" + job + "    steps: []\n", goJob, "does not run on merge_group"},
		{"list without it", "on: [push]\n" + job + "    steps: []\n", goJob, "does not run on merge_group"},
		{"other event", "on: push\n" + job + "    steps: []\n", goJob, "does not run on merge_group"},
		{"check by its name", "on:\n  push:\njobs:\n  reuse:\n    name: REUSE lint\n", []string{"REUSE lint"}, "does not run on merge_group"},
		{"branches", "on:\n  merge_group:\n    branches: [release]\n" + job + "    steps: []\n", goJob, "has filters"},
		{"types", "on:\n  merge_group:\n    types: [destroyed]\n" + job + "    steps: []\n", goJob, "has filters"},
		{"job condition", mg + job + "    if: github.event_name != 'merge_group'\n", goJob, "skipped job counts as passed"},
		{"needs", mg + job + "    needs: build\n", goJob, "needs another one"},
		{"matrix", mg + job + "    strategy:\n      matrix:\n        os: [a, b]\n", goJob, "has a strategy"},
		{"called workflow", mg + job + "    uses: ./.github/workflows/x.yml\n", goJob, "calls a workflow"},
		{"job may fail", mg + job + "    continue-on-error: true\n", goJob, "sets continue-on-error"},
		{"step condition", mg + job + "    steps:\n      - name: x\n        if: github.event_name != 'merge_group'\n", goJob, "has the condition"},
		{"step may fail", mg + job + "    steps:\n      - name: x\n        continue-on-error: true\n", goJob, "sets continue-on-error"},
		{"push base only", mg + job + "    steps:\n      - env:\n          PUSH_BEFORE: ${{ github.event.before }}\n", goJob, "starts its commit range at"},
		{"event in a script", mg + job + "    steps:\n      - run: git log ${{ github.event.before }}\n", goJob, "reads the event in its script"},
		{"not yaml", "on: [", nil, "decode workflow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			found, err := checkMergeGroup([]byte(tc.yaml))
			if !slices.Equal(found, tc.found) {
				t.Errorf("required checks = %q, want %q", found, tc.found)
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
