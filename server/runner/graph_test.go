package runner

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"md-builder/server/store"
)

func sampleEntry() *MergedEntry {
	return &MergedEntry{
		Tags:    []string{"cpu"},
		Timeout: 300,
		Env:     map[string]string{"CC": "gcc"},
		Build:   BuildConfig{Command: CommandList{"cmake -DX=1 . && cmake --build . -j4"}},
		Unit:    &EnvConfig{Command: CommandList{"ctest -L unit"}, Timeout: 100},
		Regression: []RegressionCase{
			{Name: "heat", Command: CommandList{"python3 run_heat.py"}, Timeout: 200},
			{Name: "poisson", Command: CommandList{"python3 run_poisson.py"}, Timeout: 0},
		},
	}
}

func TestBuildTaskGraphShape(t *testing.T) {
	tasks, _, err := BuildTaskGraph(sampleEntry(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// clone, build, unit, the virtual regression stage, and one node per case.
	if len(tasks) != 6 {
		t.Fatalf("want 6 nodes (clone, build, unit, stage, 2 cases), got %d", len(tasks))
	}
	wantKinds := []string{
		store.TaskKindClone, store.TaskKindBuild, store.TaskKindUnit,
		store.TaskKindRegressionStage, store.TaskKindRegressionCase, store.TaskKindRegressionCase,
	}
	for i, kind := range wantKinds {
		if tasks[i].Kind != kind {
			t.Errorf("node %d kind: want %s, got %s", i, kind, tasks[i].Kind)
		}
	}
	// The stage is the container the cases nest under: it runs nothing, and
	// its node key is what a re-dispatch matches on.
	if tasks[3].NodeKey != RegressionStageKey {
		t.Errorf("stage node key: %q", tasks[3].NodeKey)
	}
	if tasks[4].ParentKey != RegressionStageKey || tasks[5].ParentKey != RegressionStageKey {
		t.Errorf("case nodes should nest under the stage: %q %q", tasks[4].ParentKey, tasks[5].ParentKey)
	}
	// Case nodes are named after their presets, and keyed by them too.
	if tasks[4].Name != "regression: heat" || tasks[5].Name != "regression: poisson" {
		t.Errorf("case node names: %q %q", tasks[4].Name, tasks[5].Name)
	}
	if tasks[4].NodeKey != RegressionCaseKey("heat") || tasks[5].NodeKey != RegressionCaseKey("poisson") {
		t.Errorf("case node keys: %q %q", tasks[4].NodeKey, tasks[5].NodeKey)
	}
	// clone has no dependencies: the root is a container, not a gate (it
	// only reaches a terminal state once every sub-task has).
	if len(tasks[0].Deps) != 0 {
		t.Errorf("clone deps: %v", tasks[0].Deps)
	}
	// The container is never a gate either: nothing may depend on it.
	if len(tasks[3].Deps) != 0 {
		t.Errorf("the stage must not depend on anything: %v", tasks[3].Deps)
	}
	// build depends on clone (index 0).
	if len(tasks[1].Deps) != 1 || tasks[1].Deps[0] != store.TaskSubPlaceholderBase+0 {
		t.Errorf("build deps: %v", tasks[1].Deps)
	}
	// unit and both cases depend on build (index 1), not on the container
	// that holds the cases.
	for _, i := range []int{2, 4, 5} {
		if len(tasks[i].Deps) != 1 || tasks[i].Deps[0] != store.TaskSubPlaceholderBase+1 {
			t.Errorf("node %d deps: %v", i, tasks[i].Deps)
		}
	}

	// The build snapshot carries the command and env.
	var build BuildStageConfig
	if err := json.Unmarshal([]byte(tasks[1].Config), &build); err != nil {
		t.Fatal(err)
	}
	if build.Command.String() != "cmake -DX=1 . && cmake --build . -j4" {
		t.Errorf("build snapshot wrong: %+v", build)
	}
	if build.Timeout != 300 || build.Env["CC"] != "gcc" {
		t.Errorf("build snapshot timeout/env wrong: %+v", build)
	}

	// The unit snapshot carries the command, its own timeout and workdir.
	var unit StageConfig
	if err := json.Unmarshal([]byte(tasks[2].Config), &unit); err != nil {
		t.Fatal(err)
	}
	if unit.Command.String() != "ctest -L unit" || unit.Timeout != 100 || unit.Workdir != "" {
		t.Errorf("unit snapshot wrong: %+v", unit)
	}

	// The case snapshots carry the preset name, command and timeout.
	var heat CaseStageConfig
	if err := json.Unmarshal([]byte(tasks[4].Config), &heat); err != nil {
		t.Fatal(err)
	}
	if heat.Case != "heat" || heat.Command.String() != "python3 run_heat.py" || heat.Timeout != 200 {
		t.Errorf("heat case snapshot wrong: %+v", heat)
	}
	var poisson CaseStageConfig
	if err := json.Unmarshal([]byte(tasks[5].Config), &poisson); err != nil {
		t.Fatal(err)
	}
	// Timeout 0 on the case falls back to the entry timeout (300).
	if poisson.Timeout != 300 {
		t.Errorf("poisson timeout should default to entry timeout: %d", poisson.Timeout)
	}
}

func TestBuildTaskGraphArtifactsPassthrough(t *testing.T) {
	entry := sampleEntry()
	entry.Unit.Artifacts = ArtifactPaths{"build/test_detail.xml", "build/extra.json"}
	entry.Regression[0].Artifacts = ArtifactPaths{"reg/results.json"}
	entry.Regression[0].Workdir = "regression/heat"
	tasks, _, err := BuildTaskGraph(entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	var unit StageConfig
	if err := json.Unmarshal([]byte(tasks[2].Config), &unit); err != nil {
		t.Fatal(err)
	}
	if len(unit.Artifacts) != 2 || unit.Artifacts[0] != "build/test_detail.xml" || unit.Artifacts[1] != "build/extra.json" {
		t.Errorf("unit artifacts not passed through: %+v", unit)
	}
	var heat CaseStageConfig
	if err := json.Unmarshal([]byte(tasks[4].Config), &heat); err != nil {
		t.Fatal(err)
	}
	if len(heat.Artifacts) != 1 || heat.Artifacts[0] != "reg/results.json" || heat.Workdir != "regression/heat" {
		t.Errorf("case artifacts/workdir not passed through: %+v", heat)
	}
}

// A build command is whatever the yaml author chose — the snapshot passes
// it through verbatim; no recipe is generated server-side.
func TestBuildTaskGraphBuildCommandPassthrough(t *testing.T) {
	entry := sampleEntry()
	entry.Build = BuildConfig{Command: CommandList{"./build.sh --cuda"}}
	entry.Regression = nil
	tasks, _, err := BuildTaskGraph(entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 3 { // clone, build, unit
		t.Fatalf("want 3 nodes, got %d", len(tasks))
	}
	var build BuildStageConfig
	if err := json.Unmarshal([]byte(tasks[1].Config), &build); err != nil {
		t.Fatal(err)
	}
	if build.Command.String() != "./build.sh --cuda" {
		t.Errorf("build snapshot wrong: %+v", build)
	}
}

// Without a build command the graph omits the build node and the test
// stages depend on the clone directly.
func TestBuildTaskGraphNoBuild(t *testing.T) {
	entry := sampleEntry()
	entry.Build = BuildConfig{}
	entry.Regression = nil
	tasks, _, err := BuildTaskGraph(entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 { // clone, unit
		t.Fatalf("want 2 nodes (clone, unit), got %d", len(tasks))
	}
	if tasks[1].Kind != store.TaskKindUnit {
		t.Fatalf("node 1 kind: %s", tasks[1].Kind)
	}
	if len(tasks[1].Deps) != 1 || tasks[1].Deps[0] != store.TaskSubPlaceholderBase+0 {
		t.Errorf("unit must depend on clone: %v", tasks[1].Deps)
	}
}

func TestBuildTaskGraphNil(t *testing.T) {
	if _, _, err := BuildTaskGraph(nil, nil); err == nil {
		t.Error("nil entry should error")
	}
}

// Stage descriptions land in the per-stage config snapshots so the runner
// can store them on the dispatched runs (they may change between triggers).
func TestBuildTaskGraphDescriptionPassthrough(t *testing.T) {
	entry := sampleEntry()
	entry.Build.Description = "Build the code with gcc and cmake"
	entry.Unit.Description = "Run unit tests"
	entry.RegressionDescription = "Run regression tests"
	entry.Regression[0].Description = "Heat equation convergence"
	tasks, _, err := BuildTaskGraph(entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	var build BuildStageConfig
	if err := json.Unmarshal([]byte(tasks[1].Config), &build); err != nil {
		t.Fatal(err)
	}
	if build.Description != "Build the code with gcc and cmake" {
		t.Errorf("build description not snapshotted: %+v", build)
	}
	var unit StageConfig
	if err := json.Unmarshal([]byte(tasks[2].Config), &unit); err != nil {
		t.Fatal(err)
	}
	if unit.Description != "Run unit tests" {
		t.Errorf("unit description not snapshotted: %+v", unit)
	}
	var heat CaseStageConfig
	if err := json.Unmarshal([]byte(tasks[4].Config), &heat); err != nil {
		t.Fatal(err)
	}
	if heat.Description != "Heat equation convergence" {
		t.Errorf("case description not snapshotted: %+v", heat)
	}
	// The stage's own description rides the stage node (not a snapshot: the
	// container runs nothing) and the case's rides its node.
	if tasks[3].Description != "Run regression tests" {
		t.Errorf("stage description not carried: %+v", tasks[3])
	}
	if tasks[4].Description != "Heat equation convergence" {
		t.Errorf("case description not carried: %+v", tasks[4])
	}
	// A case without a preset description stays empty.
	var poisson CaseStageConfig
	if err := json.Unmarshal([]byte(tasks[5].Config), &poisson); err != nil {
		t.Fatal(err)
	}
	if poisson.Description != "" {
		t.Errorf("poisson description should be empty: %+v", poisson)
	}
}

// The build commands run verbatim under timeout, in the workdir like any
// other stage (an out-of-source cmake is just `cmake <src>` written by hand).
func TestBuildScript(t *testing.T) {
	in := &ScriptInput{
		CommitSHA:    "abcdef123456",
		EnvName:      "cpu-node",
		EnvTags:      "cpu",
		TaskDir:      "$HOME/.md-builder/tasks/abcdef123456",
		CodeDir:      "$HOME/.md-builder/tasks/abcdef123456/code",
		Entry:        sampleEntry(),
		StageCommand: sampleEntry().Build.Command,
		Timeout:      120,
	}
	script, err := BuildStageScript(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"set -uo pipefail",
		`export MD_TASK_DIR="$HOME/.md-builder/tasks/abcdef123456"`,
		`export MD_CODE_DIR="$HOME/.md-builder/tasks/abcdef123456/code"`,
		`cd "$MD_CODE_DIR" || exit 1`,
		"timeout 120 bash -c 'cmake -DX=1 . && cmake --build . -j4'",
		"export CC='gcc'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
}

// A build command with a workdir runs there — the same workdir semantics
// as unit/regression stages.
func TestBuildScriptWorkdir(t *testing.T) {
	entry := &MergedEntry{
		Tags:  []string{"cpu"},
		Build: BuildConfig{Command: CommandList{`cmake "$MD_CODE_DIR"`, "cmake --build ."}},
	}
	in := &ScriptInput{
		TaskDir:      "$HOME/.md-builder/tasks/abcdef123456",
		CodeDir:      "$HOME/.md-builder/tasks/abcdef123456/code",
		Entry:        entry,
		StageCommand: entry.Build.Command,
		Workdir:      "build",
		Timeout:      120,
	}
	script, err := BuildStageScript(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`cd "$MD_CODE_DIR/build" || exit 1`,
		`timeout 120 bash -c 'cmake "$MD_CODE_DIR"' && \`,
		`timeout 120 bash -c 'cmake --build .'`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("workdir build script missing %q:\n%s", want, script)
		}
	}
}

func TestBuildStageScriptAndExports(t *testing.T) {
	in := &ScriptInput{
		CommitSHA:    "abcdef123456",
		EnvName:      "cpu-node",
		EnvTags:      "cpu,mpi",
		TaskDir:      "$HOME/.md-builder/tasks/abcdef123456",
		CodeDir:      "$HOME/.md-builder/tasks/abcdef123456/code",
		Entry:        sampleEntry(),
		StageCommand: CommandList{"ctest -L unit"},
		Workdir:      "tests/unit",
		Timeout:      90,
	}
	script, err := BuildStageScript(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export MD_TASK_DIR="$HOME/.md-builder/tasks/abcdef123456"`,
		`export MD_CODE_DIR="$HOME/.md-builder/tasks/abcdef123456/code"`,
		`cd "$MD_CODE_DIR/tests/unit" || exit 1`,
		"timeout 90 bash -c 'ctest -L unit'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}

	// The MD_* exports render deterministically (sorted env keys); the case
	// script additionally exports MD_CASE.
	caseIn := &ScriptInput{
		CommitSHA:    "abcdef123456",
		EnvName:      "cpu-node",
		EnvTags:      "cpu,mpi",
		TaskDir:      "$HOME/.md-builder/tasks/abcdef123456",
		CodeDir:      "$HOME/.md-builder/tasks/abcdef123456/code",
		Entry:        sampleEntry(),
		StageCommand: CommandList{"python3 run_heat.py"},
		CaseName:     "heat",
		Timeout:      90,
	}
	caseScript, err := BuildStageScript(caseIn)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export MD_COMMIT='abcdef123456'",
		"export MD_ENV_NAME='cpu-node'",
		"export MD_ENV_TAGS='cpu,mpi'",
		`export MD_TASK_DIR="$HOME/.md-builder/tasks/abcdef123456"`,
		`export MD_CODE_DIR="$HOME/.md-builder/tasks/abcdef123456/code"`,
		"export MD_CASE='heat'",
		"export CC='gcc'",
	} {
		if !strings.Contains(caseScript, want) {
			t.Errorf("case script exports missing %q:\n%s", want, caseScript)
		}
	}
}

func TestBuildStageScriptEnvScriptSource(t *testing.T) {
	in := &ScriptInput{
		TaskDir:       "$HOME/.md-builder/tasks/abcdef123456",
		CodeDir:       "$HOME/.md-builder/tasks/abcdef123456/code",
		Entry:         sampleEntry(),
		StageCommand:  CommandList{"ctest -L unit"},
		EnvScriptName: "md-builder-env-abc123def456.sh",
		Timeout:       90,
	}
	script, err := BuildStageScript(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`ENV_SCRIPT="$MD_TASK_DIR/md-builder-env-abc123def456.sh"`,
		`if [ -f "$ENV_SCRIPT" ]; then . "$ENV_SCRIPT"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("env-script block missing %q:\n%s", want, script)
		}
	}

	// Without an env script the block is absent.
	in.EnvScriptName = ""
	script, err = BuildStageScript(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, "ENV_SCRIPT") {
		t.Errorf("no env script configured: block should be absent:\n%s", script)
	}
}

// ExportEnv keeps its exported signature for tests (the preamble helper).
func TestExportEnvShape(t *testing.T) {
	in := &ScriptInput{
		CommitSHA: "abcdef123456",
		EnvName:   "cpu-node",
		EnvTags:   "cpu,mpi",
		TaskDir:   "$HOME/.md-builder/tasks/abcdef123456",
		CodeDir:   "$HOME/.md-builder/tasks/abcdef123456/code",
		Entry:     sampleEntry(),
	}
	var b strings.Builder
	ExportEnv(func(f string, args ...any) { fmt.Fprintf(&b, f, args...) }, in)
	out := b.String()
	for _, want := range []string{
		"export MD_COMMIT='abcdef123456'",
		"export MD_ENV_NAME='cpu-node'",
		"export MD_ENV_TAGS='cpu,mpi'",
		`export MD_TASK_DIR="$HOME/.md-builder/tasks/abcdef123456"`,
		`export MD_CODE_DIR="$HOME/.md-builder/tasks/abcdef123456/code"`,
		"export CC='gcc'",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("exports missing %q:\n%s", want, out)
		}
	}
}

// TestScriptSecretTokenExport: the site's secret token, when set, is
// exported as MD_SECRET_TOKEN in every stage script — quoted so
// metacharacters stay inert; unset leaves no trace of the variable.
func TestScriptSecretTokenExport(t *testing.T) {
	in := &ScriptInput{
		CommitSHA:    "abcdef123456",
		EnvName:      "cpu-node",
		EnvTags:      "cpu",
		TaskDir:      "$HOME/.md-builder/tasks/abcdef123456",
		CodeDir:      "$HOME/.md-builder/tasks/abcdef123456/code",
		Entry:        sampleEntry(),
		StageCommand: CommandList{"curl -H \"Authorization: Bearer $MD_SECRET_TOKEN\" https://mirror.internal/dataset"},
		Timeout:      90,
	}

	// Without a secret: no export line, the command reference stays.
	script, err := BuildStageScript(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, "MD_SECRET_TOKEN=") {
		t.Errorf("unset secret must not be exported:\n%s", script)
	}
	if !strings.Contains(script, "$MD_SECRET_TOKEN") {
		t.Errorf("command's reference should survive verbatim:\n%s", script)
	}

	// With a secret containing metacharacters: exported single-quoted.
	in.SecretToken = "s3cr't-$(rm -rf /)"
	script, err = BuildStageScript(in)
	if err != nil {
		t.Fatal(err)
	}
	if want := `export MD_SECRET_TOKEN='s3cr'\''t-$(rm -rf /)'`; !strings.Contains(script, want) {
		t.Errorf("secret export should be shell-quoted, want %q in:\n%s", want, script)
	}
}

// The performance stage sits next to unit: it waits for the build, then runs
// its own command. Its node key is the kind, so a re-dispatch re-arms the same
// node instead of adding a second benchmark.
func TestBuildTaskGraphPerformance(t *testing.T) {
	entry := sampleEntry()
	entry.Performance = &EnvConfig{
		Command:   CommandList{"./bench --json bench.json"},
		Workdir:   "build",
		Timeout:   1800,
		Artifacts: ArtifactPaths{"bench.json"},
		Window:    "22:00-06:00",
	}
	entry.Regression = nil
	tasks, _, err := BuildTaskGraph(entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	// clone, build, unit, performance.
	if len(tasks) != 4 {
		t.Fatalf("want 4 nodes (clone, build, unit, performance), got %d", len(tasks))
	}
	perf := tasks[3]
	if perf.Kind != store.TaskKindPerformance || perf.NodeKey != store.TaskKindPerformance {
		t.Errorf("performance node: kind %q key %q", perf.Kind, perf.NodeKey)
	}
	if perf.Name != "performance tests" {
		t.Errorf("performance node name: %q", perf.Name)
	}
	// It depends on build (index 1), not on unit or a container.
	if len(perf.Deps) != 1 || perf.Deps[0] != store.TaskSubPlaceholderBase+1 {
		t.Errorf("performance deps: %v", perf.Deps)
	}
	// The window travels on the node: that is what the scheduler reads.
	if perf.Window != "22:00-06:00" {
		t.Errorf("performance window: %q", perf.Window)
	}
	var cfg StageConfig
	if err := json.Unmarshal([]byte(perf.Config), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Command.String() != "./bench --json bench.json" || cfg.Workdir != "build" || cfg.Timeout != 1800 {
		t.Errorf("performance snapshot wrong: %+v", cfg)
	}
	if len(cfg.Artifacts) != 1 || cfg.Artifacts[0] != "bench.json" {
		t.Errorf("performance artifacts: %v", cfg.Artifacts)
	}
}

// A performance-only entry with no build waits for the clone instead.
func TestBuildTaskGraphPerformanceWithoutBuild(t *testing.T) {
	entry := sampleEntry()
	entry.Build = BuildConfig{}
	entry.Unit = nil
	entry.Regression = nil
	entry.Performance = &EnvConfig{Command: CommandList{"./bench"}}
	tasks, _, err := BuildTaskGraph(entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Fatalf("want clone + performance, got %d nodes", len(tasks))
	}
	if tasks[1].Kind != store.TaskKindPerformance {
		t.Fatalf("node 1 kind: %q", tasks[1].Kind)
	}
	if len(tasks[1].Deps) != 1 || tasks[1].Deps[0] != store.TaskSubPlaceholderBase+0 {
		t.Errorf("performance should depend on clone: %v", tasks[1].Deps)
	}
}

// Each stage keeps its own window, and the virtual regression container shows
// the entry's shared regression window — a container never runs, but the
// pipeline should display the time the fan-out is held for.
func TestBuildTaskGraphWindows(t *testing.T) {
	entry := sampleEntry()
	entry.Build.Window = "20:00-20:30"
	entry.Unit.Window = "21:00-21:30"
	entry.Performance = &EnvConfig{Command: CommandList{"./bench"}, Window: "22:00-06:00"}
	entry.Regression[0].Window = "23:00-05:00"
	entry.Regression[1].Window = "23:00-05:00"
	tasks, _, err := BuildTaskGraph(entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	// clone, build, unit, performance, stage, 2 cases.
	if len(tasks) != 7 {
		t.Fatalf("want 7 nodes, got %d", len(tasks))
	}
	want := map[int]string{
		0: "",            // clone is never windowed
		1: "20:00-20:30", // build
		2: "21:00-21:30", // unit
		3: "22:00-06:00", // performance
		4: "23:00-05:00", // the shared window on the container
	}
	for i, window := range want {
		if tasks[i].Window != window {
			t.Errorf("node %d (%s) window = %q, want %q", i, tasks[i].Kind, tasks[i].Window, window)
		}
	}
	if tasks[5].Window != "23:00-05:00" || tasks[6].Window != "23:00-05:00" {
		t.Errorf("case windows: %q %q", tasks[5].Window, tasks[6].Window)
	}

	// Cases on different windows have no shared value to show on the
	// container, so it carries none rather than a misleading one.
	entry.Regression[1].Window = "01:00-03:00"
	tasks, _, err = BuildTaskGraph(entry, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := tasks[4].Window; got != "" {
		t.Errorf("mixed case windows should leave the container unwindowed, got %q", got)
	}
	if tasks[5].Window != "23:00-05:00" || tasks[6].Window != "01:00-03:00" {
		t.Errorf("case windows: %q %q", tasks[5].Window, tasks[6].Window)
	}
}
