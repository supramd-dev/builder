package runner

import (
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

	// A push to master: everything runs, nothing carries a reason.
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
	for _, task := range tasks {
		if task.Ignored != "" {
			t.Fatalf("master: %s should not be ignored: %q", task.Kind, task.Ignored)
		}
	}

	// A push to a feature branch: the regression and its cases are still in the
	// graph, marked ignored with the reason — a filtered stage is shown, not
	// dropped.
	tasks, notes, err = BuildTaskGraph(entry, &FilterInput{Event: FilterEventPush, Branch: "feature/x"})
	if err != nil {
		t.Fatalf("feature: %v", err)
	}
	if got := kindsOf(tasks); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("feature: stages = %v, want the same five nodes", got)
	}
	if len(notes) != 1 || notes[0].Stage != store.TaskKindRegressionStage {
		t.Fatalf("feature: notes = %+v", notes)
	}
	if !strings.Contains(notes[0].Reason, "feature/x") {
		t.Fatalf("note should name the dispatch: %q", notes[0].Reason)
	}
	for _, task := range tasks {
		switch task.Kind {
		case store.TaskKindRegressionStage, store.TaskKindRegressionCase:
			if task.Ignored != notes[0].Reason {
				t.Fatalf("%s should carry the filter reason, got %q", task.Kind, task.Ignored)
			}
		default:
			if task.Ignored != "" {
				t.Fatalf("%s should run, got ignored %q", task.Kind, task.Ignored)
			}
		}
	}
}

func TestBuildTaskGraphFilteredBuildMarksDependents(t *testing.T) {
	entry := filterEntry()
	entry.Build.Only = &StageFilter{Push: &EventFilter{Branches: []string{"master"}}}
	entry.Performance = &EnvConfig{Command: CommandList{"./bench"}}

	// A merge request: the build's filter has no merge_request block, so the
	// build is out — and unit, performance and regression with it, because they
	// would otherwise run against a tree nobody built.
	tasks, notes, err := BuildTaskGraph(entry, &FilterInput{Event: FilterEventMergeRequest, Branch: "master"})
	if err != nil {
		t.Fatalf("merge request: %v", err)
	}
	if len(notes) != 4 {
		t.Fatalf("expected four notes (build, unit, performance, regression), got %+v", notes)
	}
	if notes[0].Stage != store.TaskKindBuild || !strings.Contains(notes[0].Reason, "filtered:") {
		t.Fatalf("build note = %+v", notes[0])
	}
	byKind := map[string]GraphTask{}
	for _, task := range tasks {
		byKind[task.Kind] = task
	}
	if byKind[store.TaskKindBuild].Ignored == "" {
		t.Fatalf("the build should be ignored")
	}
	for _, kind := range []string{store.TaskKindUnit, store.TaskKindPerformance, store.TaskKindRegressionStage} {
		if byKind[kind].Ignored == "" {
			t.Fatalf("%s should be ignored with the build", kind)
		}
	}
	// The reason of a dependent whose own filter DID allow it names the build,
	// not itself: "not run: the build stage does not run ...".
	if !strings.Contains(byKind[store.TaskKindUnit].Ignored, "the build stage does not run") {
		t.Fatalf("unit reason = %q, want it to name the build", byKind[store.TaskKindUnit].Ignored)
	}
	// Every case of the ignored regression stage is ignored too.
	for _, task := range tasks {
		if task.Kind == store.TaskKindRegressionCase && task.Ignored == "" {
			t.Fatalf("the regression case should be ignored with its stage")
		}
	}

	// A stage whose own filter explained it keeps its own reason.
	entry.Unit.Only = &StageFilter{Push: &EventFilter{Branches: []string{"master"}}}
	tasks, notes, err = BuildTaskGraph(entry, &FilterInput{Event: FilterEventMergeRequest, Branch: "master"})
	if err != nil {
		t.Fatalf("merge request 2: %v", err)
	}
	for _, task := range tasks {
		if task.Kind == store.TaskKindUnit && !strings.Contains(task.Ignored, "this is a merge request into master") {
			t.Fatalf("unit should carry its own filter reason, got %q", task.Ignored)
		}
	}
	if len(notes) != 4 {
		t.Fatalf("notes = %+v", notes)
	}
}

func TestBuildTaskGraphEveryStageFiltered(t *testing.T) {
	entry := &MergedEntry{
		Tags:    []string{"cpu"},
		Build:   BuildConfig{Command: CommandList{"make"}, Only: &StageFilter{Push: &EventFilter{Branches: []string{"master"}}}},
		Unit:    &EnvConfig{Command: CommandList{"ctest"}, Only: &StageFilter{Push: &EventFilter{Branches: []string{"master"}}}},
		Timeout: DefaultTimeoutSeconds,
	}
	// Every stage is filtered, but the graph is still a graph: the nodes exist
	// in status ignored, so the matrix shows three cells that explain
	// themselves rather than three dashes.
	tasks, notes, err := BuildTaskGraph(entry, &FilterInput{Event: FilterEventPush, Branch: "dev"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(notes) != 2 {
		t.Fatalf("notes = %+v", notes)
	}
	if len(tasks) != 3 {
		t.Fatalf("tasks = %v, want clone + build + unit", kindsOf(tasks))
	}
	if tasks[0].Ignored != "" {
		t.Fatalf("the clone is never filtered: %q", tasks[0].Ignored)
	}
	for _, task := range tasks[1:] {
		if task.Ignored == "" {
			t.Fatalf("%s should be ignored", task.Kind)
		}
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
