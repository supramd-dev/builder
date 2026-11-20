package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The `run` subcommand is the local counterpart of one matrix cell: it reads a
// md-builder.yaml from a directory that already holds the code, runs one
// entry's stages with the runner's own script generator, and copies the
// artifacts out. These tests cover what is this command's own behavior — the
// entry picker, the stage plan, the artifact layout, the skip cascade and the
// exit code — not the yaml parsing or the script rendering, which the runner
// package already owns.

// runYAML is a two-entry matrix: one entry with all four stages on the [local]
// tags, one with nothing but a unit test on [other].
const runYAML = `version: 3
defaults:
  build:
    command: "echo built > build.txt"
presets:
  quick:
    command: "echo case > case.txt"
    artifacts: "case.txt"
  slow:
    command: "echo slow > slow.txt"
    artifacts: "slow.txt"
matrix:
  - tags: [local]
    description: Local demo
    env:
      GREETING: "hello"
    build:
      artifacts: "build.txt"
    unit:
      command: "echo unit"
    performance:
      command: "echo bench > bench.json"
      artifacts: "bench.json"
    regression:
      use: [quick]
  - tags: [other]
    unit:
      command: "echo other"
`

// runFixture writes the yaml into a temp dir and returns its path.
func runFixture(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, defaultRunYAML), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newTestLocalRun(t *testing.T, o localRunOptions) *localRun {
	t.Helper()
	if o.YAMLPath == "" {
		o.YAMLPath = defaultRunYAML
	}
	lr, err := newLocalRun(o)
	if err != nil {
		t.Fatalf("newLocalRun: %v", err)
	}
	return lr
}

func TestLocalRunStagePlan(t *testing.T) {
	dir := runFixture(t, runYAML)
	lr := newTestLocalRun(t, localRunOptions{CodeDir: dir, EntryTags: "local"})

	stages := lr.localStages(lr.entry)
	var names []string
	for _, s := range stages {
		names = append(names, s.stage)
	}
	want := []string{"build", "unit", "performance", "regression"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("stages = %v, want %v", names, want)
	}
	// Every test stage waits for the build; the build waits for nothing (the
	// clone is taken as done).
	for _, s := range stages {
		if s.stage == "build" && s.needs != "" {
			t.Errorf("the build should not wait for anything, needs %q", s.needs)
		}
		if s.stage != "build" && s.needs != "build" {
			t.Errorf("%s should wait for the build, needs %q", s.stage, s.needs)
		}
	}
	// The case keeps its preset name and its own artifacts.
	last := stages[len(stages)-1]
	if last.caseName != "quick" || len(last.artifacts) != 1 || last.artifacts[0] != "case.txt" {
		t.Fatalf("regression case = %+v", last)
	}

	// -stage selects a subset. The plan still records what each stage waits
	// for (the graph says unit waits for build), but a dependency the caller
	// left out is simply not in the plan — so nothing gates it, and unit runs.
	lr = newTestLocalRun(t, localRunOptions{CodeDir: dir, EntryTags: "local", Stages: "unit,regression"})
	stages = lr.localStages(lr.entry)
	if len(stages) != 2 || stages[0].stage != "unit" {
		t.Fatalf("filtered plan = %+v", stages)
	}
	if _, blocked := blockedBy(stages[0].needs, nil); blocked {
		t.Fatalf("a stage whose dependency is not in the plan must not be blocked, needs %q", stages[0].needs)
	}
}

func TestLocalRunUnknownStage(t *testing.T) {
	dir := runFixture(t, runYAML)
	if _, err := newLocalRun(localRunOptions{CodeDir: dir, YAMLPath: defaultRunYAML, Stages: "compile"}); err == nil {
		t.Fatal("expected an unknown -stage to be refused")
	}
	// "perf" is accepted as an alias of performance.
	lr := newTestLocalRun(t, localRunOptions{CodeDir: dir, EntryTags: "local", Stages: "perf"})
	if !lr.stages["performance"] {
		t.Fatalf("perf should select the performance stage, got %v", lr.stages)
	}
}

func TestLocalRunEntryLookup(t *testing.T) {
	dir := runFixture(t, runYAML)
	// Tags are matched normalized: case and spaces do not matter.
	lr := newTestLocalRun(t, localRunOptions{CodeDir: dir, YAMLPath: defaultRunYAML, EntryTags: " LOCAL "})
	if lr.entry == nil || strings.Join(lr.entry.Tags, ",") != "local" {
		t.Fatalf("entry = %+v", lr.entry)
	}

	_, err := newLocalRun(localRunOptions{CodeDir: dir, YAMLPath: defaultRunYAML, EntryTags: "nope"})
	if err == nil || !strings.Contains(err.Error(), "no matrix entry with tags [nope]") {
		t.Fatalf("expected a lookup error naming the tags, got %v", err)
	}
	if !strings.Contains(err.Error(), "[local]") {
		t.Fatalf("the error should list the entries the yaml has, got %v", err)
	}
}

func TestLocalRunPicker(t *testing.T) {
	dir := runFixture(t, runYAML)
	lr := newTestLocalRun(t, localRunOptions{CodeDir: dir})

	var out bytes.Buffer
	// The list is shown, and the answer picks the entry.
	entry, err := lr.pickEntry(strings.NewReader("2\n"), &out)
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	if strings.Join(entry.Tags, ",") != "other" {
		t.Fatalf("picked %v, want [other]", entry.Tags)
	}
	if !strings.Contains(out.String(), "1) [local] Local demo") || !strings.Contains(out.String(), "2) [other]") {
		t.Fatalf("the list should describe both entries, got %q", out.String())
	}

	// An empty line takes the first entry; a closed stdin does too.
	entry, err = lr.pickEntry(strings.NewReader("\n"), &out)
	if err != nil || strings.Join(entry.Tags, ",") != "local" {
		t.Fatalf("default pick = %+v, %v", entry, err)
	}
	entry, err = lr.pickEntry(strings.NewReader(""), &out)
	if err != nil || strings.Join(entry.Tags, ",") != "local" {
		t.Fatalf("EOF pick = %+v, %v", entry, err)
	}

	// Garbage is refused and the question repeats; 3 is out of range.
	entry, err = lr.pickEntry(strings.NewReader("3\nx\n2\n"), &out)
	if err != nil || strings.Join(entry.Tags, ",") != "other" {
		t.Fatalf("pick after bad answers = %+v, %v", entry, err)
	}
	if !strings.Contains(out.String(), "enter a number between 1 and 2") {
		t.Fatalf("expected the retry hint, got %q", out.String())
	}
}

func TestLocalRunExecutesStagesAndCollectsArtifacts(t *testing.T) {
	dir := runFixture(t, runYAML)
	artDir := filepath.Join(t.TempDir(), "artifacts")
	lr := newTestLocalRun(t, localRunOptions{
		CodeDir:     dir,
		EntryTags:   "local",
		ArtifactDir: artDir,
	})

	var out, errw bytes.Buffer
	if code := lr.run(strings.NewReader(""), &out, &errw, false); code != 0 {
		t.Fatalf("run exit %d; stderr:\n%s", code, errw.String())
	}
	if !strings.Contains(out.String(), "4 passed, 0 failed, 0 skipped") {
		t.Fatalf("summary should count four passes, got:\n%s", out.String())
	}

	// One directory per stage, named after the stage kind (a case adds its
	// preset name), each holding the stage's log and its artifact files.
	for _, want := range []struct{ dir, file string }{
		{"build", "build.txt"},
		{"build", "output.log"},
		{"performance", "bench.json"},
		{"regression_case-quick", "case.txt"},
		{"unit", "output.log"},
	} {
		path := filepath.Join(artDir, want.dir, want.file)
		if _, err := os.Stat(path); err != nil {
			t.Errorf("missing %s: %v", path, err)
		}
	}
	content, err := os.ReadFile(filepath.Join(artDir, "build", "build.txt"))
	if err != nil || strings.TrimSpace(string(content)) != "built" {
		t.Fatalf("build artifact = %q, %v", content, err)
	}
	// The unit stage's command output is in the log and on the terminal.
	log, err := os.ReadFile(filepath.Join(artDir, "unit", "output.log"))
	if err != nil || !strings.Contains(string(log), "unit") {
		t.Fatalf("unit log = %q, %v", log, err)
	}
	if !strings.Contains(out.String(), "unit") {
		t.Fatalf("the command output should be echoed, got:\n%s", out.String())
	}
}

func TestLocalRunSkipsBehindAFailure(t *testing.T) {
	const failing = `version: 3
defaults:
  build:
    command: "exit 3"
matrix:
  - tags: [local]
    build: {}
    unit:
      command: "echo unit"
    regression:
      use: [quick]
presets:
  quick:
    command: "echo quick"
`
	dir := runFixture(t, failing)
	lr := newTestLocalRun(t, localRunOptions{CodeDir: dir, EntryTags: "local", ArtifactDir: filepath.Join(dir, "out")})

	var out, errw bytes.Buffer
	if code := lr.run(strings.NewReader(""), &out, &errw, false); code != 1 {
		t.Fatalf("a failing run should exit 1, got %d", code)
	}
	if !strings.Contains(out.String(), "✗ build") || !strings.Contains(out.String(), "exit code 3") {
		t.Fatalf("the build failure should be named with its exit code, got:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "0 passed, 1 failed, 2 skipped") {
		t.Fatalf("the stages behind the failure should be skipped, got:\n%s", out.String())
	}
	// Nothing behind the build ran: no unit log was written.
	if _, err := os.Stat(filepath.Join(dir, "out", "unit", "output.log")); err == nil {
		t.Fatal("a skipped stage should not run")
	}

	// -keep-going runs the independent stages anyway and still fails the run.
	lr = newTestLocalRun(t, localRunOptions{
		CodeDir: dir, EntryTags: "local", KeepGoing: true, ArtifactDir: filepath.Join(dir, "out2"),
	})
	out.Reset()
	errw.Reset()
	if code := lr.run(strings.NewReader(""), &out, &errw, false); code != 1 {
		t.Fatalf("keep-going run should still exit 1, got %d", code)
	}
	if !strings.Contains(out.String(), "2 passed, 1 failed, 0 skipped") {
		t.Fatalf("keep-going should run the two test stages, got:\n%s", out.String())
	}
}

func TestLocalRunEnvironmentAndVariables(t *testing.T) {
	const yaml = `version: 3
defaults:
  build:
    command: "echo build"
matrix:
  - tags: [local]
    build: {}
    env:
      LITERAL: "$HOME-not-expanded"
    variables:
      DERIVED: "x-$MD_ENV_TAGS"
    unit:
      command: "echo \"lit=$LITERAL\" && echo \"derived=$DERIVED\" && echo \"tags=$MD_ENV_TAGS\""
`
	dir := runFixture(t, yaml)
	artDir := filepath.Join(t.TempDir(), "artifacts")
	lr := newTestLocalRun(t, localRunOptions{CodeDir: dir, EntryTags: "local", ArtifactDir: artDir, Commit: "abc123"})

	var out, errw bytes.Buffer
	if code := lr.run(strings.NewReader(""), &out, &errw, false); code != 0 {
		t.Fatalf("run exit %d; stderr:\n%s", code, errw.String())
	}
	log, err := os.ReadFile(filepath.Join(artDir, "unit", "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(log)
	// env values stay literal, variables expand the built-ins, and the MD_*
	// the runner exports are all there.
	if !strings.Contains(got, `lit=$HOME-not-expanded`) {
		t.Errorf("env value should stay literal, got:\n%s", got)
	}
	if !strings.Contains(got, "derived=x-local") {
		t.Errorf("variables should expand MD_* references, got:\n%s", got)
	}
	if !strings.Contains(got, "tags=local") {
		t.Errorf("MD_ENV_TAGS should be exported, got:\n%s", got)
	}
}

func TestLocalRunStageFilterAndArtifactDir(t *testing.T) {
	dir := runFixture(t, runYAML)
	artDir := filepath.Join(t.TempDir(), "art")
	lr := newTestLocalRun(t, localRunOptions{
		CodeDir: dir, EntryTags: "local", Stages: "unit", ArtifactDir: artDir,
	})

	var out, errw bytes.Buffer
	if code := lr.run(strings.NewReader(""), &out, &errw, false); code != 0 {
		t.Fatalf("run exit %d; stderr:\n%s", code, errw.String())
	}
	entries, err := os.ReadDir(artDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "unit" {
		t.Fatalf("only the unit stage should have run, got %v", entries)
	}
}

func TestLocalRunNothingToRun(t *testing.T) {
	dir := runFixture(t, runYAML)
	// [other] has no performance stage, so asking for it explicitly plans
	// nothing — which is an error, not a silent success.
	lr := newTestLocalRun(t, localRunOptions{CodeDir: dir, EntryTags: "other", Stages: "performance"})

	var out, errw bytes.Buffer
	if code := lr.run(strings.NewReader(""), &out, &errw, false); code != 1 {
		t.Fatalf("expected exit 1, got %d", code)
	}
	if !strings.Contains(errw.String(), "defines no stage to run") {
		t.Fatalf("expected an explanation, got %q", errw.String())
	}
}

func TestLocalRunArtifactPathResolution(t *testing.T) {
	dir := t.TempDir()
	lr := &localRun{codeDir: dir}
	// Relative past the workdir, absolute passes through.
	if got := lr.resolveArtifactPath("out.xml", "regression/heat"); got != filepath.Join(dir, "regression/heat", "out.xml") {
		t.Errorf("artifact under a workdir = %q", got)
	}
	if got := lr.resolveArtifactPath("out.xml", ""); got != filepath.Join(dir, "out.xml") {
		t.Errorf("artifact without a workdir = %q", got)
	}
	if got := lr.resolveArtifactPath("/tmp/abs.xml", "any"); got != "/tmp/abs.xml" {
		t.Errorf("absolute artifact = %q", got)
	}
}

func TestSanitizePathSegment(t *testing.T) {
	cases := map[string]string{
		"heat":      "heat",
		"a b":       "a_b",
		"../escape": ".._escape",
		"2d/heat":   "2d_heat",
		"":          "_",
		"..":        "_",
	}
	for in, want := range cases {
		if got := sanitizePathSegment(in); got != want {
			t.Errorf("sanitizePathSegment(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestLocalRunIsOffline pins the property the command is defined by: `run`
// talks to nothing. It does not read the server config, open the database,
// start an HTTP client or reach object storage — the only processes it starts
// are the stage's own shell and `git rev-parse` for MD_COMMIT.
//
// The check parses the file rather than grepping it, so a comment saying
// "no store.Open here" is not mistaken for the call.
func TestLocalRunIsOffline(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "run.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}

	// The imports a local run may need. Anything that could reach a server
	// (net, net/http, database/sql, the API, the object-storage client, the
	// config loader) would appear here.
	allowed := map[string]bool{
		"bufio": true, "errors": true, "flag": true, "fmt": true,
		"io": true, "os": true, "os/exec": true, "path/filepath": true,
		"sort": true, "strconv": true, "strings": true, "time": true,
		"md-builder/server/runner": true,
		// Only the task-kind and path constants: the assertions below check
		// that nothing here opens or holds a Store.
		"md-builder/server/store": true,
	}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			t.Fatalf("import path %s: %v", imp.Path.Value, err)
		}
		if !allowed[path] {
			t.Errorf("run.go imports %q: a local run must not talk to the server", path)
		}
	}

	// No *store.Store value, no store.Open call: the store package is here for
	// constants only.
	ast.Inspect(file, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := v.X.(*ast.Ident); ok && id.Name == "store" {
				switch v.Sel.Name {
				case "Open", "Store":
					t.Errorf("run.go references store.%s: a local run must not touch the database",
						v.Sel.Name)
				}
			}
		}
		return true
	})

	// The only processes it starts: a stage's bash, and git for MD_COMMIT.
	want := map[string]bool{"bash": true, "git": true}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Command" {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "exec" {
			return true
		}
		if name, ok := call.Args[0].(*ast.BasicLit); ok {
			if prog, err := strconv.Unquote(name.Value); err == nil && !want[prog] {
				t.Errorf("run.go starts %q, which an offline run has no business starting", prog)
			}
		}
		return true
	})
}
