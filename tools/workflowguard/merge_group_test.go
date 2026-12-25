// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

package workflowguard

import (
	"cmp"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"regexp"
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

// groupCommit is the commit a merge group is tested at, and what a checkout takes by itself.
const groupCommit = "${{ github.sha }}"

// thisRepository is what a checkout reads by itself.
const thisRepository = "${{ github.repository }}"

// ownRunGroups are the concurrency groups that no two merge groups share: a merge group has no
// pull request number, so the run id names the group. In a shared one, GitHub cancels a run that
// is waiting when the next one arrives, even without cancel-in-progress.
var ownRunGroups = []string{
	"${{ github.workflow }}-${{ github.event.number || github.run_id }}",
	"${{ github.workflow }}-${{ github.event.pull_request.number || github.run_id }}",
}

// everyGroup are the filters of a merge_group trigger that leave no merge group out:
// checks_requested is the event of a new group.
var everyGroup = []string{"<nil>", "map[]", "map[types:checks_requested]", "map[types:[checks_requested]]"}

type guardedStep struct {
	Name            string            `yaml:"name"`
	If              any               `yaml:"if"`
	ContinueOnError any               `yaml:"continue-on-error"`
	Env             map[string]string `yaml:"env"`
	Uses            string            `yaml:"uses"`
	With            map[string]any    `yaml:"with"`
	Shell           string            `yaml:"shell"`
	Run             string            `yaml:"run"`
}

type guardedDefaults struct {
	Run struct {
		Shell string `yaml:"shell"`
	} `yaml:"run"`
}

type guardedJob struct {
	Name            string            `yaml:"name"`
	If              any               `yaml:"if"`
	Needs           any               `yaml:"needs"`
	Strategy        any               `yaml:"strategy"`
	RunsOn          any               `yaml:"runs-on"`
	Uses            string            `yaml:"uses"`
	ContinueOnError any               `yaml:"continue-on-error"`
	Concurrency     any               `yaml:"concurrency"`
	Env             map[string]string `yaml:"env"`
	Defaults        guardedDefaults   `yaml:"defaults"`
	Steps           []guardedStep     `yaml:"steps"`
}

type guardedWorkflow struct {
	On          any                   `yaml:"on"`
	Concurrency any                   `yaml:"concurrency"`
	Env         map[string]string     `yaml:"env"`
	Defaults    guardedDefaults       `yaml:"defaults"`
	Jobs        map[string]guardedJob `yaml:"jobs"`
}

// checkMergeGroup returns the required checks the workflow reports, and an error when one of
// them has a setting, among those the functions below name, that keeps it from deciding on every
// merge group. It does not notice a step that reads a value only a pull request has.
func checkMergeGroup(raw []byte) ([]string, error) {
	var wf guardedWorkflow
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
		job.Defaults.Run.Shell = cmp.Or(job.Defaults.Run.Shell, wf.Defaults.Run.Shell)
		if err := checkRequiredJob(job); err != nil {
			return found, fmt.Errorf("%s: %w", name, err)
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	return found, checkWorkflowSettings(wf)
}

// checkWorkflowSettings refuses the settings of a whole workflow that keep a required check in
// it from deciding on every merge group.
func checkWorkflowSettings(wf guardedWorkflow) error {
	if err := checkMergeGroupTrigger(wf.On); err != nil {
		return err
	}
	if err := checkConcurrency(wf.Concurrency); err != nil {
		return err
	}
	return checkRangeEnv(wf.Env)
}

// checkConcurrency refuses a group that two merge groups could share.
func checkConcurrency(concurrency any) error {
	group := concurrency
	if settings, ok := concurrency.(map[string]any); ok {
		group = settings["group"]
	}
	if concurrency != nil && !slices.Contains(ownRunGroups, fmt.Sprint(group)) {
		return fmt.Errorf("concurrency group %v is not known to be the run's own, and a shared one can cancel the check of another merge group: want one of %q", group, ownRunGroups)
	}
	return nil
}

// checkShell refuses a shell that could run a script without stopping at its first failure.
// bash stops there. Whether the default does is for checkDefaultShell to say.
func checkShell(shell string) error {
	if shell != "" && shell != "bash" {
		return fmt.Errorf("runs scripts with the shell %q, want bash or the default", shell)
	}
	return nil
}

// namedIndex is an index into a context by a name: github['event'] is the same as github.event.
var namedIndex = regexp.MustCompile(`\['([^']*)'\]`)

// plainNames spells the names in the expressions of a text one way: in lower case, as GitHub does
// not tell cases apart, with a dot before each name and without spaces.
func plainNames(text string) string {
	return namedIndex.ReplaceAllString(strings.ToLower(strings.Join(strings.Fields(text), "")), ".$1")
}

// checkRangeEnv refuses variables that take a commit range from the push event only, or a value
// from the event by an index that is not a plain name.
func checkRangeEnv(env map[string]string) error {
	for key, value := range env {
		plain := plainNames(value)
		if value != rangeBase && (key == "PUSH_BEFORE" || strings.Contains(plain, "github.event.before") || strings.Contains(plain, "github.event[")) {
			return fmt.Errorf("starts its commit range at %s, want %s", value, rangeBase)
		}
	}
	return nil
}

// checkCheckout refuses a checkout of anything but the commit of the merge group. The names of
// an action and of its inputs are not case sensitive.
func checkCheckout(step guardedStep) error {
	if !strings.HasPrefix(strings.ToLower(step.Uses), "actions/checkout@") {
		return nil
	}
	for key, value := range step.With {
		key = strings.ToLower(key)
		if key == "repository" && value != thisRepository || key == "ref" && value != groupCommit {
			return fmt.Errorf("checks out %s %v, want the commit of the merge group: leave it out, or write %s or %s", key, value, thisRepository, groupCommit)
		}
	}
	return nil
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
		if filters, runs = on["merge_group"]; !slices.Contains(everyGroup, fmt.Sprint(filters)) {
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
	case job.Concurrency != nil:
		return fmt.Errorf("the job has a concurrency group, which can cancel the check")
	}
	return checkJobSteps(job)
}

// checkJobSteps refuses a step, or a setting its steps inherit, that lets the check pass on a
// failure or on another commit.
func checkJobSteps(job guardedJob) error {
	if err := checkShell(job.Defaults.Run.Shell); err != nil {
		return err
	}
	if err := checkRangeEnv(job.Env); err != nil {
		return err
	}
	for _, step := range job.Steps {
		step.Shell = cmp.Or(step.Shell, job.Defaults.Run.Shell)
		if err := cmp.Or(checkRequiredStep(step), checkDefaultShell(job.RunsOn, step)); err != nil {
			return fmt.Errorf("step %q %w", step.Name, err)
		}
	}
	return nil
}

// checkRequiredStep refuses a step whose condition or continue-on-error would let the check
// pass without it, one that reads another commit or a commit range from the push event only,
// and a shell that runs past a failure. step.Shell is the shell the step inherits when it names
// none itself. Beyond that and checkDefaultShell, nothing judges what a script does.
func checkRequiredStep(step guardedStep) error {
	script := plainNames(step.Run)
	switch {
	case !conditionAllowed(step):
		return fmt.Errorf("has the condition %v, want none, %s, or %s with a script whose last line is exit 1", step.If, notOnDraft, onDraft)
	case step.ContinueOnError != nil:
		return fmt.Errorf("sets continue-on-error")
	case strings.Contains(script, "github.event.") || strings.Contains(script, "github.event["):
		return fmt.Errorf("reads the event in its script, want it in env")
	}
	if err := checkShell(step.Shell); err != nil {
		return err
	}
	if err := checkCheckout(step); err != nil {
		return err
	}
	return checkRangeEnv(step.Env)
}

// checkDefaultShell refuses a script that runs in the default shell where that one can run past
// a failure: in a pipeline, and on a runner that is not known to be Linux, as the default on
// Windows does not stop at a failing command. It knows the runners GitHub names ubuntu-.
func checkDefaultShell(runner any, step guardedStep) error {
	if step.Run == "" || step.Shell != "" {
		return nil
	}
	if hasPipe(step.Run) {
		return fmt.Errorf("has a | in its script and runs in the default shell, which has no pipefail: add shell: bash, also when the | is no pipe")
	}
	if name, ok := runner.(string); !ok || !strings.HasPrefix(name, "ubuntu-") {
		return fmt.Errorf("runs in the default shell of the runner %v, which is not known to stop at a failure: add shell: bash", runner)
	}
	return nil
}

// hasPipe reports whether a script has a | that is not part of ||. It does not parse the script,
// so a | in a string, a comment, a case pattern or >| counts too.
func hasPipe(script string) bool {
	return strings.Contains(strings.ReplaceAll(script, "||", ""), "|")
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
	return condition == notOnDraft || condition == onDraft && strings.HasSuffix("\n"+strings.TrimSpace(step.Run), "\nexit 1")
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

// rangeScripts are the scripts of the two steps of ci.yml that read a commit range. Outside a
// pull request, each refuses an empty base.
var rangeScripts = []string{
	`if [ "$EVENT_NAME" = "pull_request" ]; then
  git log -z --format='%H%n%B' "$PR_BASE..$PR_HEAD" > "$RUNNER_TEMP/commit-messages"
  printf '%s\n' "$PR_BODY" > "$RUNNER_TEMP/pr-text.txt"
  go run ./tools/commitmsg -messages="$RUNNER_TEMP/commit-messages" -text="$RUNNER_TEMP/pr-text.txt"
else
  git log -z --format='%H%n%B' "${PUSH_BEFORE:?no base commit}..$PUSH_HEAD" > "$RUNNER_TEMP/commit-messages"
  go run ./tools/commitmsg -messages="$RUNNER_TEMP/commit-messages"
fi
`,
	`if [ "$EVENT_NAME" = "pull_request" ]; then
  printf '%s\n' "$PR_BODY" > "$RUNNER_TEMP/pr-body.txt"
  go tool -modfile=tools/go/go.mod standardsctl docs references --path=. \
    --base="$PR_BASE" --head="$PR_HEAD" --pr-body-file="$RUNNER_TEMP/pr-body.txt"
else
  go tool -modfile=tools/go/go.mod standardsctl docs references --path=. \
    --base="${PUSH_BEFORE:?no base commit}" --head="$PUSH_HEAD"
fi
`,
}

// rangeEnv is the whole env of these two steps.
var rangeEnv = map[string]string{
	"EVENT_NAME":  "${{ github.event_name }}",
	"PR_BASE":     "${{ github.event.pull_request.base.sha }}",
	"PR_HEAD":     "${{ github.event.pull_request.head.sha }}",
	"PR_BODY":     "${{ github.event.pull_request.body }}",
	"PUSH_BEFORE": rangeBase,
	"PUSH_HEAD":   groupCommit,
}

// TestCommitRangeStepsNameTheirBase pins the script and the env of these two steps whole: a
// script that ignores the base, or its own failure, passes the check on nothing, and so does a
// range that starts at its own end.
func TestCommitRangeStepsNameTheirBase(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var wf guardedWorkflow
	if err := yaml.Load(raw, &wf); err != nil {
		t.Fatal(err)
	}
	var scripts []string
	for _, step := range wf.Jobs["go"].Steps {
		if maps.Equal(step.Env, rangeEnv) {
			scripts = append(scripts, step.Run)
		}
	}
	if !slices.Equal(scripts, rangeScripts) {
		t.Errorf("the steps of ci.yml with the env %q run\n%q\nwant\n%q", rangeEnv, scripts, rangeScripts)
	}
}

const (
	mg  = "on:\n  merge_group:\n"
	job = "jobs:\n  go:\n    runs-on: ubuntu-26.04\n"
)

var goJob = []string{"go"}

type mergeGroupCase struct {
	name, yaml string
	found      []string
	wantErr    string
}

func TestCheckMergeGroup(t *testing.T) {
	runMergeGroupCases(t, []mergeGroupCase{
		{"trigger and base", mg + job + "    steps:\n      - env:\n          PUSH_BEFORE: " + rangeBase + "\n", goJob, ""},
		{"one event", "on: merge_group\n" + job + "    steps: []\n", goJob, ""},
		{"list", "'on': [push, merge_group]\n" + job + "    steps: []\n", goJob, ""},
		{"draft steps", mg + job + "    steps:\n      - if: github.event.pull_request.draft == true\n        run: |\n          echo draft\n          exit 1\n      - if: github.event.pull_request.draft != true\n      - if: ${{ github.event.pull_request.draft != true }}\n", goJob, ""},
		{"default type", "on:\n  merge_group:\n    types: [checks_requested]\n" + job + "    steps: []\n", goJob, ""},
		{"default type alone", "on:\n  merge_group:\n    types: checks_requested\n" + job + "    steps: []\n", goJob, ""},
		{"empty filters", "on:\n  merge_group: {}\n" + job + "    steps: []\n", goJob, ""},
		{"event name in a script", mg + job + "    steps:\n      - run: echo ${{ github.event_name }}\n", goJob, ""},
		{"draft condition turned round", mg + job + "    steps:\n      - if: github.event.pull_request.draft == true\n        run: make lint\n", goJob, "has the condition"},
		{"draft stop of one line", mg + job + "    steps:\n      - if: github.event.pull_request.draft == true\n        run: exit 1\n", goJob, ""},
		{"draft stop that goes on", mg + job + "    steps:\n      - if: github.event.pull_request.draft == true\n        run: |\n          exit 1\n          true\n", goJob, "has the condition"},
		{"draft stop in an echo", mg + job + "    steps:\n      - if: github.event.pull_request.draft == true\n        run: echo exit 1\n", goJob, "has the condition"},
		{"action on a draft only", mg + job + "    steps:\n      - if: github.event.pull_request.draft == true\n        uses: a/b@v1\n", goJob, "has the condition"},
		{"push base in another name", mg + job + "    steps:\n      - env:\n          BASE: ${{ github.event.before }}\n", goJob, "starts its commit range at"},
		{"comment names the push base", mg + "# github.event.before\n" + job + "    steps: []\n", goJob, ""},
		{"push base by its index", mg + job + "    steps:\n      - env:\n          BASE: ${{ github.event['before'] }}\n", goJob, "starts its commit range at"},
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
	})
}

// TestCheckMergeGroupSettings covers the settings that change what a step reads or whether its
// failure counts.
func TestCheckMergeGroupSettings(t *testing.T) {
	const checkout = mg + job + "    steps:\n      - uses: actions/checkout@v7\n        with:\n          "
	const steps = job + "    steps: []\n"
	runMergeGroupCases(t, []mergeGroupCase{
		{"checkout of the group", checkout + "ref: ${{ github.sha }}\n          fetch-depth: 0\n", goJob, ""},
		{"ref of another action", mg + job + "    steps:\n      - uses: a/b@v1\n        with:\n          ref: main\n", goJob, ""},
		{"checkout of main", checkout + "ref: main\n", goJob, "checks out ref main"},
		{"checkout of main, other case", mg + job + "    steps:\n      - uses: Actions/Checkout@v7\n        with:\n          REF: main\n", goJob, "checks out ref main"},
		{"checkout of another repository", checkout + "repository: a/b\n", goJob, "checks out repository a/b"},
		{"checkout of this repository", checkout + "repository: ${{ github.repository }}\n", goJob, ""},
		{"main of this repository", checkout + "repository: ${{ github.repository }}\n          ref: main\n", goJob, "checks out ref main"},
		{"push base by the index of the event", mg + job + "    steps:\n      - env:\n          BASE: ${{ github['event'].before }}\n", goJob, "starts its commit range at"},
		{"push base with spaces", mg + job + "    steps:\n      - env:\n          BASE: ${{ github.event . before }}\n", goJob, "starts its commit range at"},
		{"event by an unknown index", mg + job + "    steps:\n      - env:\n          BASE: ${{ github.event[matrix.x] }}\n", goJob, "starts its commit range at"},
		{"other value by its index", mg + job + "    steps:\n      - env:\n          TITLE: ${{ github.event['pull_request'].title }}\n", goJob, ""},
		{"event in a script by the index of the event", mg + job + "    steps:\n      - run: git log ${{ github['event'].before }}\n", goJob, "reads the event in its script"},
		{"event in a script by an unknown index", mg + job + "    steps:\n      - run: git log ${{ github.event[matrix.x] }}\n", goJob, "reads the event in its script"},
		{"push base in capitals", mg + job + "    steps:\n      - env:\n          BASE: ${{ github.Event.Before }}\n", goJob, "starts its commit range at"},
		{"push base by its index in capitals", mg + job + "    steps:\n      - env:\n          BASE: ${{ GitHub.Event['before'] }}\n", goJob, "starts its commit range at"},
		{"event in a script in capitals", mg + job + "    steps:\n      - run: git log ${{ github.Event.Before }}\n", goJob, "reads the event in its script"},
		{"event in a script by its index in capitals", mg + job + "    steps:\n      - run: git log ${{ github.Event['before'] }}\n", goJob, "reads the event in its script"},
		{"pipe in the default shell", mg + job + "    steps:\n      - run: go test ./... | tee log\n", goJob, "has a | in its script"},
		{"pipe after an or in the default shell", mg + job + "    steps:\n      - run: a || b |& tee log\n", goJob, "has a | in its script"},
		{"or in the default shell", mg + job + "    steps:\n      - run: a || b\n", goJob, ""},
		{"pipe in bash", mg + job + "    steps:\n      - shell: bash\n        run: a | b\n", goJob, ""},
		{"pipe in bash of the job", mg + job + "    defaults:\n      run:\n        shell: bash\n    steps:\n      - run: a | b\n", goJob, ""},
		{"pipe in bash of the workflow", mg + "defaults:\n  run:\n    shell: bash\n" + job + "    steps:\n      - run: a | b\n", goJob, ""},
		{"bash", mg + "defaults:\n  run:\n    shell: bash\n" + job + "    defaults:\n      run:\n        shell: bash\n    steps:\n      - shell: bash\n", goJob, ""},
		{"shell of a step", mg + job + "    steps:\n      - shell: bash {0}\n", goJob, "runs scripts with the shell"},
		{"shell of a job", mg + job + "    defaults:\n      run:\n        shell: bash {0}\n", goJob, "runs scripts with the shell"},
		{"shell of a workflow", mg + "defaults:\n  run:\n    shell: bash {0}\n" + steps, goJob, "runs scripts with the shell"},
		{"workflow shell that no job uses", mg + "defaults:\n  run:\n    shell: sh\n" + job + "    defaults:\n      run:\n        shell: bash\n    steps:\n      - run: a\n", goJob, ""},
		{"shell of a step over bash", mg + "defaults:\n  run:\n    shell: bash\n" + job + "    steps:\n      - shell: bash {0}\n", goJob, "runs scripts with the shell"},
		{"shell of a job over bash", mg + "defaults:\n  run:\n    shell: bash\n" + job + "    defaults:\n      run:\n        shell: bash {0}\n    steps:\n      - run: a\n", goJob, "runs scripts with the shell"},
		{"sh", mg + job + "    steps:\n      - shell: sh\n", goJob, "runs scripts with the shell"},
		{"group of the run", mg + "concurrency:\n  group: " + ownRunGroups[0] + "\n  cancel-in-progress: ${{ github.event_name == 'pull_request' }}\n" + steps, goJob, ""},
		{"group of the run by pull request", mg + "concurrency: " + ownRunGroups[1] + "\n" + steps, goJob, ""},
		{"shared group that cancels", mg + "concurrency:\n  group: ci\n  cancel-in-progress: true\n" + steps, goJob, "can cancel the check"},
		{"shared group that waits", mg + "concurrency: ci-${{ github.workflow }}\n" + steps, goJob, "can cancel the check"},
		{"group of a job", mg + job + "    concurrency: ci\n", goJob, "can cancel the check"},
		{"push base in a job", mg + job + "    env:\n      BASE: ${{ github.event.before }}\n", goJob, "starts its commit range at"},
		{"push base in a workflow", mg + "env:\n  BASE: ${{ github.event.before }}\n" + steps, goJob, "starts its commit range at"},
		{"other variables", mg + "env:\n  A: b\n" + job + "    env:\n      C: ${{ github.sha }}\n", goJob, ""},
	})
}

// TestCheckMergeGroupDefaultShell covers the runners whose default shell a required check may use.
func TestCheckMergeGroupDefaultShell(t *testing.T) {
	const (
		on       = "jobs:\n  go:\n    runs-on: "
		commands = "    steps:\n      - run: |\n          false\n          echo done\n"
		refused  = "runs in the default shell of the runner"
	)
	runMergeGroupCases(t, []mergeGroupCase{
		{"ubuntu", mg + on + "ubuntu-latest\n" + commands, goJob, ""},
		{"windows", mg + on + "windows-latest\n" + commands, goJob, refused + " windows-latest"},
		{"windows, one command", mg + on + "windows-latest\n    steps:\n      - run: go vet ./...\n", goJob, refused},
		{"windows, bash of the step", mg + on + "windows-latest\n    steps:\n      - shell: bash\n        run: go vet ./...\n", goJob, ""},
		{"windows, bash of the workflow", mg + "defaults:\n  run:\n    shell: bash\n" + on + "windows-latest\n" + commands, goJob, ""},
		{"windows, no script", mg + on + "windows-latest\n    steps:\n      - uses: a/b@v1\n", goJob, ""},
		{"runner from an expression", mg + on + "${{ vars.RUNNER }}\n" + commands, goJob, refused},
		{"list of labels", mg + on + "[self-hosted, ubuntu-26.04]\n" + commands, goJob, refused},
		{"no runner", mg + "jobs:\n  go:\n" + commands, goJob, refused},
		{"quoted pipe", mg + on + "ubuntu-latest\n    steps:\n      - run: echo \"a|b\"\n", goJob, "add shell: bash, also when the | is no pipe"},
	})
}

func runMergeGroupCases(t *testing.T, cases []mergeGroupCase) {
	t.Helper()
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
