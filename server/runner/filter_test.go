package runner

import (
	"errors"
	"strings"
	"testing"

	"md-builder/server/store"
)

// --- matching ---

func TestStageFilterMatches(t *testing.T) {
	pushMaster := &StageFilter{Push: &EventFilter{Branches: []string{"master", "develop"}}}
	mrMaster := &StageFilter{MergeRequest: &EventFilter{Branches: []string{"master"}}}
	both := &StageFilter{
		Push:         &EventFilter{Branches: []string{"master"}},
		MergeRequest: &EventFilter{Branches: []string{"master"}},
	}

	cases := []struct {
		name   string
		filter *StageFilter
		in     *FilterInput
		want   bool
	}{
		{"no filter matches a push", nil, &FilterInput{Event: FilterEventPush, Branch: "feature/x"}, true},
		{"no filter matches nothing at all", &StageFilter{}, &FilterInput{Event: FilterEventPush, Branch: "x"}, true},
		{"no input never filters", pushMaster, nil, true},
		{"push to a listed branch", pushMaster, &FilterInput{Event: FilterEventPush, Branch: "master"}, true},
		{"push to another branch", pushMaster, &FilterInput{Event: FilterEventPush, Branch: "feature/x"}, false},
		{"a push filter alone does not let a merge request through", pushMaster,
			&FilterInput{Event: FilterEventMergeRequest, Branch: "master"}, false},
		{"a merge request filter alone does not let a push through", mrMaster,
			&FilterInput{Event: FilterEventPush, Branch: "master"}, false},
		{"both blocks match their own event", both, &FilterInput{Event: FilterEventPush, Branch: "master"}, true},
		{"both blocks: MR target branch", both, &FilterInput{Event: FilterEventMergeRequest, Branch: "master"}, true},
		{"both blocks: MR into another branch", both, &FilterInput{Event: FilterEventMergeRequest, Branch: "release"}, false},
		{"a tag push is not a branch push", pushMaster,
			&FilterInput{Event: FilterEventPush, Branch: "master", Tag: "v1.0"}, false},
		{"a tag filter matches a tag push",
			&StageFilter{Push: &EventFilter{Tags: []string{"v*"}}},
			&FilterInput{Event: FilterEventPush, Tag: "v1.2.0"}, true},
		{"a tag filter does not match a branch push of the same name",
			&StageFilter{Push: &EventFilter{Tags: []string{"v*"}}},
			&FilterInput{Event: FilterEventPush, Branch: "vnext"}, false},
		{"an unknown event is never matched by a filter", pushMaster,
			&FilterInput{Event: "schedule", Branch: "master"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.filter.Matches(tc.in); got != tc.want {
				t.Fatalf("Matches(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestMatchBranch(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"master", "master", true},
		{"master", "master2", false},
		{"master", "origin/master", false},
		{"*", "master", true},
		{"*", "release/1.2", false}, // * stays inside a path segment
		{"release/*", "release/1.2", true},
		{"release/*", "release/1.2/hotfix", false},
		{"release/**", "release/1.2/hotfix", true},
		{"**", "anything/at/all", true},
		{"feature/*-fix", "feature/login-fix", true},
		{"feature/*-fix", "feature/login-bug", false},
		{"v?", "v1", true},
		{"v?", "v10", false},
		{"v?", "v/", false},
		{"hotfix/**", "hotfix/", true},
		{"main", "mai", false},
		{"mai", "main", false},
		{"**/x", "a/b/x", true},
		{"**/x", "x", true},
	}
	for _, tc := range cases {
		if got := matchBranch(tc.pattern, tc.name); got != tc.want {
			t.Errorf("matchBranch(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}
}

func TestStageFilterReason(t *testing.T) {
	f := &StageFilter{Push: &EventFilter{Branches: []string{"master", "develop"}}}
	got := f.Reason(&FilterInput{Event: FilterEventPush, Branch: "feature/x"})
	want := "filtered: only push to master, develop; this is a push to feature/x"
	if got != want {
		t.Fatalf("Reason = %q, want %q", got, want)
	}

	tags := (&StageFilter{Push: &EventFilter{Tags: []string{"v*"}}}).
		Reason(&FilterInput{Event: FilterEventMergeRequest, Branch: "master"})
	if !strings.Contains(tags, "push of tag v*") || !strings.Contains(tags, "merge request into master") {
		t.Fatalf("tag reason reads wrong: %q", tags)
	}

	mr := (&StageFilter{MergeRequest: &EventFilter{Branches: []string{"master"}}}).
		Reason(&FilterInput{Event: FilterEventPush, Branch: "develop"})
	if !strings.Contains(mr, "merge request to master") || !strings.Contains(mr, "a push to develop") {
		t.Fatalf("MR reason reads wrong: %q", mr)
	}
}

// --- parsing and validation ---

func TestParseConfigStageFilters(t *testing.T) {
	const valid = `version: 3
defaults:
  build:
    command: "make -j8"
presets:
  heat:
    command: "./run_heat"
matrix:
  - tags: [cpu]
    unit:
      command: "ctest -L unit"
      only:
        merge_request:
          branches: [master]
    regression:
      use: [heat]
      only:
        push:
          branches: [master, develop]
          tags: ["v*"]
`

	entries, err := ParseConfig([]byte(valid))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if entries[0].Unit == nil || entries[0].Unit.Only == nil || entries[0].Unit.Only.MergeRequest == nil {
		t.Fatalf("unit filter did not survive the parse: %+v", entries[0].Unit)
	}
	reg := entries[0].RegressionOnly
	if reg == nil || reg.Push == nil {
		t.Fatalf("regression filter did not survive the parse: %+v", reg)
	}
	if len(reg.Push.Branches) != 2 || len(reg.Push.Tags) != 1 {
		t.Fatalf("regression filter = %+v", reg.Push)
	}
	// Nothing on the build: an absent filter is no restriction.
	if !entries[0].Build.Only.Empty() {
		t.Fatalf("build filter should be empty, got %+v", entries[0].Build.Only)
	}

	bad := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "empty event block",
			yaml: matrixWith(`
      only:
        push: {}`),
			want: "needs branches:",
		},
		{
			name: "tags on a merge request",
			yaml: matrixWith(`
      only:
        merge_request:
          tags: ["v*"]`),
			want: "only.merge_request: tags: is not supported",
		},
		{
			name: "empty pattern",
			yaml: matrixWith(`
      only:
        push:
          branches: [""]`),
			want: "empty pattern",
		},
		{
			name: "unknown event",
			yaml: matrixWith(`
      only:
        schedule:
          branches: [master]`),
			want: "field schedule not found",
		},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected a parse error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// matrixWith embeds one regression block fragment into a minimal matrix.
func matrixWith(fragment string) string {
	return `version: 3
defaults:
  build:
    command: "make -j8"
presets:
  heat:
    command: "./run_heat"
matrix:
  - tags: [cpu]
    unit:
      command: "ctest -L unit"
    regression:
      use: [heat]` + fragment + "\n"
}

func TestParseConfigPresetFilterRefused(t *testing.T) {
	yaml := `version: 3
defaults:
  build:
    command: "make -j8"
presets:
  heat:
    command: "./run_heat"
    only:
      push:
        branches: [master]
matrix:
  - tags: [cpu]
    regression:
      use: [heat]
`
	_, err := ParseConfig([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), "not allowed on a preset") {
		t.Fatalf("expected a preset-level filter to be refused, got %v", err)
	}
}

func TestDefaultsFilterMerges(t *testing.T) {
	yaml := `version: 3
defaults:
  build:
    command: "make -j8"
  regression:
    only:
      push:
        branches: [master]
matrix:
  - tags: [cpu]
    regression:
      use: [heat]
  - tags: [gpu]
    regression:
      use: [heat]
      only:
        merge_request:
          branches: [master]
presets:
  heat:
    command: "./run_heat"
`
	entries, err := ParseConfig([]byte(yaml))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if entries[0].RegressionOnly == nil || entries[0].RegressionOnly.Push == nil {
		t.Fatalf("entry 1 should inherit the defaults' filter, got %+v", entries[0].RegressionOnly)
	}
	if entries[1].RegressionOnly == nil || entries[1].RegressionOnly.MergeRequest == nil ||
		entries[1].RegressionOnly.Push != nil {
		t.Fatalf("entry 2's own filter should win whole, got %+v", entries[1].RegressionOnly)
	}
}

// --- graph construction ---

// filterEntry is a minimal entry with a build, a unit stage and one regression
// case.
func filterEntry() *MergedEntry {
	return &MergedEntry{
		Tags:    []string{"cpu"},
		Build:   BuildConfig{Command: CommandList{"make"}},
		Unit:    &EnvConfig{Command: CommandList{"ctest"}},
		Timeout: DefaultTimeoutSeconds,
		Regression: []RegressionCase{
			{Name: "heat", Command: CommandList{"./run_heat"}, Timeout: DefaultTimeoutSeconds},
		},
	}
}

// kindsOf returns the node kinds of a graph, in creation order.
func kindsOf(tasks []GraphTask) []string {
	out := make([]string, len(tasks))
	for i := range tasks {
		out[i] = tasks[i].Kind
	}
	return out
}

func TestBuildTaskGraphFiltersStages(t *testing.T) {
	entry := filterEntry()
	entry.RegressionOnly = &StageFilter{Push: &EventFilter{Branches: []string{"master"}}}

	// A push to master: everything runs.
	tasks, notes, err := BuildTaskGraph(entry, &FilterInput{Event: FilterEventPush, Branch: "master"})
	if err != nil {
		t.Fatalf("master: %v", err)
	}
	if len(notes) != 0 {
		t.Fatalf("master: no stage should be filtered, got %+v", notes)
	}
	want := []string{store.TaskKindClone, store.TaskKindBuild, store.TaskKindUnit,
		store.TaskKindRegressionStage, store.TaskKindRegressionCase}
	if got := kindsOf(tasks); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("master: stages = %v, want %v", got, want)
	}

	// A push to a feature branch: the regression (and its cases) is absent.
	tasks, notes, err = BuildTaskGraph(entry, &FilterInput{Event: FilterEventPush, Branch: "feature/x"})
	if err != nil {
		t.Fatalf("feature: %v", err)
	}
	want = []string{store.TaskKindClone, store.TaskKindBuild, store.TaskKindUnit}
	if got := kindsOf(tasks); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("feature: stages = %v, want %v", got, want)
	}
	if len(notes) != 1 || notes[0].Stage != store.TaskKindRegressionStage {
		t.Fatalf("feature: notes = %+v", notes)
	}
	if !strings.Contains(notes[0].Reason, "feature/x") {
		t.Fatalf("note should name the dispatch: %q", notes[0].Reason)
	}
}

func TestBuildTaskGraphFilteredBuildTakesDependents(t *testing.T) {
	entry := filterEntry()
	entry.Build.Only = &StageFilter{Push: &EventFilter{Branches: []string{"master"}}}

	// A merge request: the build's filter has no merge_request block, so the
	// build is out — and unit, performance and regression with it, because they
	// would otherwise run against a tree nobody built.
	entry.Performance = &EnvConfig{Command: CommandList{"./bench"}}
	tasks, notes, err := BuildTaskGraph(entry, &FilterInput{Event: FilterEventMergeRequest, Branch: "master"})
	// Four stages filtered leaves only the clone: nothing to run, so the graph
	// is refused — with the notes still returned, so the caller can report why.
	if !errors.Is(err, ErrNothingToRun) {
		t.Fatalf("merge request: expected ErrNothingToRun, got %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("merge request: tasks = %v, want none", kindsOf(tasks))
	}
	if len(notes) != 4 {
		t.Fatalf("expected four notes (build, unit, performance, regression), got %+v", notes)
	}
	if notes[0].Stage != store.TaskKindBuild || !strings.Contains(notes[0].Reason, "filtered:") {
		t.Fatalf("build note = %+v", notes[0])
	}
	for _, n := range notes[1:] {
		if !strings.Contains(n.Reason, "the build stage does not run") {
			t.Fatalf("dependent %s should name the build as the cause: %q", n.Stage, n.Reason)
		}
	}
}

func TestBuildTaskGraphEveryStageFiltered(t *testing.T) {
	entry := &MergedEntry{
		Tags:    []string{"cpu"},
		Build:   BuildConfig{Command: CommandList{"make"}},
		Unit:    &EnvConfig{Command: CommandList{"ctest"}, Only: &StageFilter{Push: &EventFilter{Branches: []string{"master"}}}},
		Timeout: DefaultTimeoutSeconds,
	}
	// The build runs (no filter), the unit does not: a graph of just the clone
	// and the build is fine, and the note explains the missing stage.
	tasks, notes, err := BuildTaskGraph(entry, &FilterInput{Event: FilterEventPush, Branch: "dev"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(tasks) != 2 || len(notes) != 1 || notes[0].Stage != store.TaskKindUnit {
		t.Fatalf("tasks = %v, notes = %+v", kindsOf(tasks), notes)
	}

	// Everything filtered: an error that says so, instead of "the entry defines
	// no stages" — which would send the operator looking for a yaml bug.
	entry.Build.Only = &StageFilter{Push: &EventFilter{Branches: []string{"master"}}}
	_, _, err = BuildTaskGraph(entry, &FilterInput{Event: FilterEventPush, Branch: "dev"})
	if !errors.Is(err, ErrNothingToRun) {
		t.Fatalf("expected ErrNothingToRun, got %v", err)
	}
	if !strings.Contains(err.Error(), "build") || !strings.Contains(err.Error(), "unit") {
		t.Fatalf("the error should name the filtered stages, got %v", err)
	}
}

func TestBuildTaskGraphNoFilterWithoutInput(t *testing.T) {
	entry := filterEntry()
	entry.RegressionOnly = &StageFilter{Push: &EventFilter{Branches: []string{"master"}}}

	// The manual dispatch passes nil: nothing is filtered, however restrictive
	// the yaml is.
	tasks, notes, err := BuildTaskGraph(entry, nil)
	if err != nil {
		t.Fatalf("manual: %v", err)
	}
	if len(notes) != 0 || len(tasks) != 5 {
		t.Fatalf("manual: tasks = %v, notes = %+v", kindsOf(tasks), notes)
	}
}
