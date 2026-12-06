package main

// The `run` subcommand: run a md-builder.yaml matrix entry on the machine the
// binary runs on, without the server, the database, SSH or a clone.
//
// It is OFFLINE by contract: it talks to nothing. No HTTP, no database, no
// object storage, no server config file — starting it on a laptop with no
// network is the normal case, and the only processes it starts are the
// stage's own shell and `git rev-parse` (for MD_COMMIT, and only when the
// directory is a repository). Nothing is recorded anywhere: the run leaves
// its output in the artifact directory and exits. That is also why nothing in
// this file constructs a *store.Store — the store package is imported for
// the task-kind constants the stage plan is spelled in, not to open anything.
// TestLocalRunIsOffline asserts the property.
//
// It is the local counterpart of one matrix cell. The directory it is started
// in already holds the code (the clone is taken as done) and the
// md-builder.yaml, so the command only has to do what the runner does after
// the clone: pick an entry, run its stages in dependency order, fetch the
// artifacts back, and say what happened.
//
// What is shared with the server is the part that must not drift: the yaml is
// parsed by runner.ParseConfig (same strict decoding, same defaults merging,
// same validation), the stage order is the graph runner.BuildTaskGraph builds,
// and every command runs through runner.BuildStageScript — the same preamble,
// the same workdir semantics, the same `timeout` wrappers, the same MD_*
// variables. What differs is the transport: os/exec instead of SSH, so the
// script runs here rather than on a registered environment.
//
// Artifacts go to a directory instead of object storage: each stage gets its
// own subdirectory, named after the stage and its attempt, so two runs of the
// same stage never overwrite each other.

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"md-builder/server/runner"
	"md-builder/server/store"
)

// defaultRunArtifactDir is where the artifacts of a `run` land when -artifacts
// is not given: <code dir>/.md-builder-run/artifacts. Hidden and inside the
// tree so a local run leaves its output next to the code it tested, and a
// .gitignore entry keeps it out of commits.
const defaultRunArtifactDir = ".md-builder-run/artifacts"

// defaultRunYAML is the file the subcommand reads when -yaml is not given.
const defaultRunYAML = "md-builder.yaml"

// runSubcommand is the entry point behind `md-builder run`. Every flag is
// optional: with none, it reads ./md-builder.yaml, asks which entry to run and
// writes its artifacts under .md-builder-run/artifacts.
func runSubcommand() int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "%s\n\n", fsUsage)
		fmt.Fprintf(out, "Usage: md-builder run [flags]\n\n")
		fmt.Fprintf(out, "Runs one md-builder.yaml matrix entry on THIS machine, from a directory that\n"+
			"already holds the code (the clone is taken as done) and the yaml. Stage\n"+
			"commands run exactly as the runner would run them on an environment: same\n"+
			"workdir semantics, same MD_* variables, same timeout wrappers, same env and\n"+
			"variables exports. Artifacts are copied into the artifact directory.\n\n"+
			"Offline: no server, no database, no network. Nothing is reported back.\n\n")
		fs.PrintDefaults()
	}
	yamlPath := fs.String("yaml", defaultRunYAML, "path of the md-builder.yaml to read")
	codeDir := fs.String("dir", ".", "the code directory (the working directory for the run)")
	entryFlag := fs.String("entry", "", "matrix entry to run, by its tags (comma separated); omitted = ask")
	artifactDir := fs.String("artifacts", "", "directory the artifact files are copied to (default: "+defaultRunArtifactDir+" under the code directory)")
	only := fs.String("stage", "", "run only these stages (comma separated: build, unit, performance, regression); default: every stage of the entry")
	commit := fs.String("commit", "", "value of MD_COMMIT (default: git HEAD when the directory is a repository, else empty)")
	keepGoing := fs.Bool("keep-going", false, "keep running the independent stages after one fails (default: stop at the first failure)")
	listOnly := fs.Bool("list", false, "list the matrix entries and exit")
	timeoutOverride := fs.Int("timeout", 0, "override every stage timeout, in seconds")
	if err := fs.Parse(os.Args[2:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "error: unexpected argument %q (the yaml path is -yaml)\n", fs.Arg(0))
		return 2
	}

	run, err := newLocalRun(localRunOptions{
		YAMLPath:        *yamlPath,
		CodeDir:         *codeDir,
		EntryTags:       *entryFlag,
		ArtifactDir:     *artifactDir,
		Stages:          *only,
		Commit:          *commit,
		KeepGoing:       *keepGoing,
		ListOnly:        *listOnly,
		TimeoutOverride: *timeoutOverride,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if *listOnly {
		run.printEntries(os.Stdout)
		return 0
	}
	// Prompt only when there is a terminal to prompt on. A run from a script,
	// a CI job or a pipe would otherwise sit waiting for an answer nobody is
	// going to type — so a non-interactive run takes the first entry (or the
	// one -entry named) and says which.
	return run.run(os.Stdin, os.Stdout, os.Stderr, stdinIsTerminal())
}

const fsUsage = "md-builder run — run one md-builder.yaml matrix entry locally (no server, no SSH)"

// localRunOptions is the parsed `run` invocation.
type localRunOptions struct {
	YAMLPath        string
	CodeDir         string
	EntryTags       string
	ArtifactDir     string
	Stages          string
	Commit          string
	KeepGoing       bool
	ListOnly        bool
	TimeoutOverride int
}

// stageResult is what one stage of the local run produced.
type stageResult struct {
	stage    string // build | unit | performance | regression:<case>
	kind     string // the task kind behind it (store.TaskKind*), for the run dir name
	caseName string // regression case name ("" otherwise)
	dir      string // artifact directory of this stage
	logPath  string // file holding the stage's combined output
	started  time.Time
	duration time.Duration
	exitCode int  // the command's exit code (124 = timed out, -1 = it never ran)
	passed   bool // the verdict
	skipped  bool // not run at all (contract: an upstream stage failed)
	reason   string
}

// localRun is a prepared run: the parsed entries, the chosen one and the
// resolved paths. Preparing is separate from executing so the entry picker can
// be exercised, and so a bad yaml or a bad flag fails before anything runs.
type localRun struct {
	opts    localRunOptions
	codeDir string // absolute
	artDir  string // absolute, created on demand
	commit  string
	entries []runner.MergedEntry
	entry   *runner.MergedEntry
	stages  map[string]bool // the stages requested on the command line (nil = all)
}

// newLocalRun reads and parses the yaml, resolves the paths and picks the
// entry. The entry is chosen from -entry when given; otherwise the caller
// asks (see run) — newLocalRun only prepares what the question is about.
func newLocalRun(o localRunOptions) (*localRun, error) {
	codeDir, err := filepath.Abs(o.CodeDir)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", o.CodeDir, err)
	}
	if st, err := os.Stat(codeDir); err != nil {
		return nil, fmt.Errorf("code directory: %w", err)
	} else if !st.IsDir() {
		return nil, fmt.Errorf("code directory %s is not a directory", codeDir)
	}

	yamlPath := o.YAMLPath
	if !filepath.IsAbs(yamlPath) {
		yamlPath = filepath.Join(codeDir, yamlPath)
	}
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		return nil, fmt.Errorf("read the yaml: %w", err)
	}
	entries, err := runner.ParseConfig(data)
	if err != nil {
		return nil, err
	}

	artDir := strings.TrimSpace(o.ArtifactDir)
	if artDir == "" {
		artDir = filepath.Join(codeDir, defaultRunArtifactDir)
	} else if !filepath.IsAbs(artDir) {
		artDir = filepath.Join(codeDir, artDir)
	}

	lr := &localRun{
		opts:    o,
		codeDir: codeDir,
		artDir:  artDir,
		commit:  strings.TrimSpace(o.Commit),
		entries: entries,
	}
	if lr.commit == "" {
		lr.commit = gitHead(codeDir) // empty when there is no repository: MD_COMMIT stays unset
	}
	if s := strings.TrimSpace(o.Stages); s != "" {
		lr.stages = map[string]bool{}
		for _, name := range strings.Split(s, ",") {
			name = strings.ToLower(strings.TrimSpace(name))
			switch name {
			case "", "perf":
				if name == "perf" {
					lr.stages["performance"] = true
				}
			case "build", "unit", "performance", "regression":
				lr.stages[name] = true
			default:
				return nil, fmt.Errorf("-stage: unknown stage %q (build, unit, performance, regression)", name)
			}
		}
		if len(lr.stages) == 0 {
			return nil, errors.New("-stage: name at least one stage (build, unit, performance, regression)")
		}
	}

	if want := strings.TrimSpace(o.EntryTags); want != "" {
		entry, err := findEntry(entries, want)
		if err != nil {
			return nil, err
		}
		lr.entry = entry
	}
	return lr, nil
}

// findEntry matches -entry against the entries' tags. The comparison is on the
// normalized tag set (trimmed, lowercased, order kept), the way the runner
// keys entries: "[CPU, MPI]" finds tags: [cpu, mpi].
func findEntry(entries []runner.MergedEntry, want string) (*runner.MergedEntry, error) {
	wantTags := splitTagList(want)
	wantKey := strings.Join(wantTags, ",")
	for i := range entries {
		if strings.Join(entries[i].Tags, ",") == wantKey {
			return &entries[i], nil
		}
	}
	var have []string
	for i := range entries {
		have = append(have, "["+strings.Join(entries[i].Tags, ",")+"]")
	}
	return nil, fmt.Errorf("no matrix entry with tags [%s]; the yaml defines %s", wantKey, strings.Join(have, ", "))
}

// splitTagList normalizes a comma-separated tag list the way entry tags are
// normalized in the yaml (trim + lowercase; empty entries dropped).
func splitTagList(s string) []string {
	out := make([]string, 0, 4)
	for _, t := range strings.Split(s, ",") {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// gitHead reads HEAD's commit id from the code directory, so MD_COMMIT is the
// revision actually checked out. A directory without a repository (or without
// git installed) yields "" — a local run does not need a commit id, and the
// yaml's commands may never look at one.
func gitHead(dir string) string {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// printEntries lists the matrix, the way the picker shows it.
func (lr *localRun) printEntries(w io.Writer) {
	fmt.Fprintf(w, "%s defines %d matrix %s:\n", lr.opts.YAMLPath, len(lr.entries), plural(len(lr.entries), "entry", "entries"))
	for i := range lr.entries {
		e := &lr.entries[i]
		fmt.Fprintf(w, "  %d) [%s] %s\n", i+1, strings.Join(e.Tags, ","), describeEntry(e))
	}
}

// describeEntry summarizes what an entry would run.
func describeEntry(e *runner.MergedEntry) string {
	var parts []string
	if e.Description != "" {
		parts = append(parts, e.Description)
	}
	var stages []string
	if !e.Build.Command.IsEmpty() {
		stages = append(stages, "build")
	}
	if e.Unit != nil {
		stages = append(stages, "unit")
	}
	if e.Performance != nil {
		stages = append(stages, "performance")
	}
	if len(e.Regression) > 0 {
		stages = append(stages, fmt.Sprintf("regression (%d %s)", len(e.Regression), plural(len(e.Regression), "case", "cases")))
	}
	parts = append(parts, "stages: "+strings.Join(stages, ", "))
	return strings.Join(parts, " — ")
}

// pickEntry asks which entry to run, reading one line from in. The default is
// the first entry, and a closed stdin takes it: a pipeline or a cron job that
// does not answer still runs something rather than hanging.
func (lr *localRun) pickEntry(in io.Reader, out io.Writer) (*runner.MergedEntry, error) {
	fmt.Fprintf(out, "%s defines %d matrix %s:\n", lr.opts.YAMLPath, len(lr.entries), plural(len(lr.entries), "entry", "entries"))
	for i := range lr.entries {
		e := &lr.entries[i]
		fmt.Fprintf(out, "  %d) [%s] %s\n", i+1, strings.Join(e.Tags, ","), describeEntry(e))
	}
	reader := bufio.NewReader(in)
	for {
		fmt.Fprintf(out, "Run which entry? [1] ")
		line, err := reader.ReadString('\n')
		answer := strings.TrimSpace(line)
		if err != nil && answer == "" {
			// EOF: take the default rather than refusing to run.
			fmt.Fprintln(out, "1")
			return &lr.entries[0], nil
		}
		switch {
		case answer == "":
			return &lr.entries[0], nil
		case isIndex(answer, len(lr.entries)):
			n := 0
			for _, r := range answer {
				n = n*10 + int(r-'0')
			}
			return &lr.entries[n-1], nil
		}
		fmt.Fprintf(out, "  enter a number between 1 and %d\n", len(lr.entries))
	}
}

// stdinIsTerminal reports whether the command was started with a terminal on
// stdin (what makes the entry prompt meaningful).
func stdinIsTerminal() bool {
	st, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}

// isIndex reports whether s is a decimal number in 1..max.
func isIndex(s string, max int) bool {
	if s == "" || len(s) > 6 {
		return false
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
		n = n*10 + int(r-'0')
	}
	return n >= 1 && n <= max
}

// plural picks the singular or plural form of a word.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// localStage is one stage of the local run, resolved from the entry.
type localStage struct {
	name      string // display name ("build", "unit tests", "regression: heat")
	stage     string // build | unit | performance | regression
	kind      string // store.TaskKind* — names the artifact directory
	caseName  string // the preset's name, for regression cases
	command   runner.CommandList
	workdir   string
	timeout   int
	artifacts runner.ArtifactPaths
	// needs is the stage this one waits for ("" = nothing: the graph's
	// dependency was the clone, which a local run takes as done).
	needs string
	// ignored is set when the yaml's stage filter kept the stage out. Only a
	// filtered dispatch carries it; an offline run passes no filter input, so
	// this stays empty — it is here so a future `-event`/`-branch` flag can
	// reuse the plan unchanged.
	ignored string
}

// localStages resolves the entry into the ordered list of stages to run.
//
// The list is the task graph's, not a second opinion about it:
// runner.BuildTaskGraph decides which stages an entry has, in what order, and
// what waits for what, and this only maps each node onto the command to run
// here. A local run and a dispatched one therefore cannot drift — the clone
// node is the one node dropped, because the checkout is the premise of the
// command. A nil filter input means no stage is filtered: there is no event
// and no branch in an offline run to judge one by.
//
// The ordering is the graph's creation order, and the cases of one regression
// stage run one after another rather than in parallel: one process on one
// machine, and interleaved output from several cases is unreadable. That is
// the only difference from a dispatched graph.
func (lr *localRun) localStages(entry *runner.MergedEntry) []localStage {
	graph, _, err := runner.BuildTaskGraph(entry, nil)
	if err != nil {
		// The stage list came from a yaml ParseConfig already accepted, so the
		// only way here is a graph the runner itself would refuse (duplicate
		// case names): report it as "nothing to run" rather than guess.
		return nil
	}
	on := func(name string) bool { return lr.stages == nil || lr.stages[name] }

	// Names of the nodes by placeholder index, so a node's dependency can be
	// spelled as the stage it waits for.
	names := make([]string, len(graph))
	for i := range graph {
		names[i] = stageOfKind(graph[i].Kind)
	}

	var stages []localStage
	for i := range graph {
		node := &graph[i]
		if node.Kind == store.TaskKindClone {
			continue // the checkout is taken as done
		}
		if store.TaskKindVirtual(node.Kind) {
			// The regression container runs nothing: its cases are the work.
			// It is still in `names`, so a case that named it as a dependency
			// would resolve — but cases depend on the build, not on it.
			continue
		}
		stage := stageOfKind(node.Kind)
		if !on(stage) {
			continue
		}
		ls := localStage{
			name:    node.Name,
			stage:   stage,
			kind:    node.Kind,
			needs:   dependencyStage(node.Deps, names),
			ignored: node.Ignored,
		}
		if node.Kind == store.TaskKindRegressionCase {
			ls.caseName = strings.TrimPrefix(node.NodeKey, store.TaskKindRegressionStage+":")
		}
		ls.command, ls.workdir, ls.timeout, ls.artifacts = lr.stageConfig(entry, node.Kind, ls.caseName)
		stages = append(stages, ls)
	}
	return stages
}

// stageOfKind maps a task kind to the stage name the command line uses.
func stageOfKind(kind string) string {
	switch kind {
	case store.TaskKindRegressionCase, store.TaskKindRegressionStage:
		return "regression"
	default:
		return kind
	}
}

// dependencyStage spells the stage a node waits for: the graph's dependency
// placeholder resolved to the dependency's stage name, or "" when the node
// depends on the clone (which a local run takes as done).
func dependencyStage(deps []int64, names []string) string {
	for _, d := range deps {
		if d < store.TaskSubPlaceholderBase {
			continue
		}
		idx := int(d - store.TaskSubPlaceholderBase)
		if idx < 0 || idx >= len(names) {
			continue
		}
		if names[idx] == store.TaskKindClone {
			continue // satisfied before the run starts
		}
		return names[idx]
	}
	return ""
}

// stageConfig reads one stage's command, workdir, timeout and artifact files
// off the merged entry — the same fields the runner's node snapshots carry.
func (lr *localRun) stageConfig(entry *runner.MergedEntry, kind, caseName string) (runner.CommandList, string, int, runner.ArtifactPaths) {
	switch kind {
	case store.TaskKindBuild:
		return entry.Build.Command.Clean(), entry.Build.Workdir,
			runner.ResolveStageTimeout(0, entry), entry.Build.Artifacts.Clean()
	case store.TaskKindUnit:
		// BuildTaskGraph only emits the node when the entry defines it.
		return entry.Unit.Command.Clean(), entry.Unit.Workdir,
			runner.ResolveStageTimeout(entry.Unit.Timeout, entry), entry.Unit.Artifacts.Clean()
	case store.TaskKindPerformance:
		return entry.Performance.Command.Clean(), entry.Performance.Workdir,
			runner.ResolveStageTimeout(entry.Performance.Timeout, entry), entry.Performance.Artifacts.Clean()
	}
	for i := range entry.Regression {
		if c := &entry.Regression[i]; c.Name == caseName {
			return c.Command.Clean(), c.Workdir,
				runner.ResolveStageTimeout(c.Timeout, entry), c.Artifacts.Clean()
		}
	}
	return nil, "", runner.ResolveStageTimeout(0, entry), nil
}

// run executes the chosen entry's stages and writes a report. It is the
// command's whole behavior after flag parsing: pick, plan, execute, report.
func (lr *localRun) run(in io.Reader, out, errw io.Writer, interactive bool) int {
	entry := lr.entry
	if entry == nil {
		if !interactive {
			fmt.Fprintf(out, "stdin is not a terminal: running the first entry (use -entry to pick another)\n")
			entry = &lr.entries[0]
		}
	}
	if entry == nil {
		picked, err := lr.pickEntry(in, out)
		if err != nil {
			fmt.Fprintf(errw, "error: %v\n", err)
			return 1
		}
		entry = picked
	}
	// The stages (and their scripts) read the entry through the run: one
	// place, so a picked entry and a -entry one behave identically.
	lr.entry = entry

	stages := lr.localStages(entry)
	if len(stages) == 0 {
		fmt.Fprintf(errw, "error: the entry [%s] defines no stage to run%s\n",
			strings.Join(entry.Tags, ","), lr.stageFilterNote())
		return 1
	}
	if err := os.MkdirAll(lr.artDir, 0o755); err != nil {
		fmt.Fprintf(errw, "error: create the artifact directory: %v\n", err)
		return 1
	}

	fmt.Fprintf(out, "entry [%s] %s\n", strings.Join(entry.Tags, ","), entry.Description)
	fmt.Fprintf(out, "code:      %s\n", lr.codeDir)
	if lr.commit != "" {
		fmt.Fprintf(out, "commit:    %s\n", lr.commit)
	}
	fmt.Fprintf(out, "artifacts: %s\n\n", lr.artDir)

	timeoutWarning(errw)
	results := make([]stageResult, 0, len(stages))
	failedGate := ""
	for i := range stages {
		st := &stages[i]
		// A stage whose upstream did not pass is skipped, exactly as the
		// graph would skip it — unless -keep-going asked to run on anyway.
		if st.needs != "" && !lr.opts.KeepGoing {
			if reason, blocked := blockedBy(st.needs, results); blocked {
				fmt.Fprintf(out, "— %s: skipped (%s)\n", st.name, reason)
				results = append(results, stageResult{
					stage: st.name, kind: st.kind, caseName: st.caseName,
					skipped: true, reason: reason, exitCode: -1,
				})
				if failedGate == "" {
					failedGate = st.name
				}
				continue
			}
		}
		res := lr.runStage(st, out, errw)
		results = append(results, res)
	}

	return lr.report(results, out, errw)
}

// stageFilterNote says why nothing was planned, when -stage is the reason.
func (lr *localRun) stageFilterNote() string {
	if lr.stages == nil {
		return ""
	}
	names := make([]string, 0, len(lr.stages))
	for name := range lr.stages {
		names = append(names, name)
	}
	return " (and -stage selected " + strings.Join(names, ", ") + ")"
}

// blockedBy reports whether the stage a stage waits for did not pass, and the
// sentence saying so.
func blockedBy(need string, results []stageResult) (string, bool) {
	for i := range results {
		r := &results[i]
		if r.stage != need {
			continue
		}
		if r.skipped {
			return r.reason, true
		}
		if !r.passed {
			return "upstream stage " + r.stage + " failed", true
		}
		return "", false
	}
	return "", false
}

// runStage executes one stage: render the runner's script, run it here with
// bash, copy the artifact files, and keep the output in a log file.
func (lr *localRun) runStage(st *localStage, out, errw io.Writer) stageResult {
	res := stageResult{stage: st.name, kind: st.kind, caseName: st.caseName, started: time.Now()}
	res.dir = lr.stageDir(st)

	timeout := st.timeout
	if lr.opts.TimeoutOverride > 0 {
		timeout = lr.opts.TimeoutOverride
	}

	script, err := runner.BuildStageScript(&runner.ScriptInput{
		CommitSHA:    lr.commit,
		EnvName:      "local",
		EnvTags:      strings.Join(lr.entry.Tags, ","),
		TaskDir:      lr.artDir,
		CodeDir:      lr.codeDir,
		Entry:        lr.entry,
		AllowedEnv:   splitAllowedEnv(store.DefaultAllowedEnvVars),
		StageCommand: st.command,
		Workdir:      st.workdir,
		CaseName:     st.caseName,
		Timeout:      timeout,
	})
	if err != nil {
		res.duration = time.Since(res.started)
		res.reason = "stage script is invalid: " + err.Error()
		res.exitCode = -1
		fmt.Fprintf(errw, "✗ %s: %s\n", st.name, res.reason)
		return res
	}

	script = withTimeoutShim(script)

	fmt.Fprintf(out, "▶ %s%s\n", st.name, describeWorkdir(st.workdir))
	if err := os.MkdirAll(res.dir, 0o755); err != nil {
		res.duration = time.Since(res.started)
		res.reason = "create the artifact directory: " + err.Error()
		res.exitCode = -1
		fmt.Fprintf(errw, "✗ %s: %s\n", st.name, res.reason)
		return res
	}

	logPath := filepath.Join(res.dir, "output.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		res.duration = time.Since(res.started)
		res.reason = "create the log: " + err.Error()
		res.exitCode = -1
		fmt.Fprintf(errw, "✗ %s: %s\n", st.name, res.reason)
		return res
	}
	defer logFile.Close()
	res.logPath = logPath
	// The command's own output goes to the log and to the terminal: a local
	// run is watched, but the log is what survives it.
	tee := io.MultiWriter(out, logFile)

	cmd := exec.Command("bash", "-s")
	cmd.Dir = lr.codeDir
	// The script arrives on stdin: the process must not inherit the terminal,
	// or bash would read the caller's answers from it (and wait for input on
	// a run the yaml never asked to be interactive).
	cmd.Stdin = strings.NewReader(script)
	cmd.Stdout = tee
	cmd.Stderr = tee
	// A local bash session does not need the surrounding environment's
	// variables for the stage to work, but the yaml's `variables` templates
	// may reference the allow-listed host ones (HOME, PATH, …): pass the
	// process environment through, exactly as an SSH session would have the
	// login shell's.
	cmd.Env = os.Environ()
	runErr := cmd.Run()
	res.duration = time.Since(res.started)
	res.exitCode = exitCodeOf(cmd, runErr)

	// The artifacts the yaml names, copied into the stage's directory. A
	// missing file is a note in the log, not a failure: the runner's rule.
	lr.copyArtifacts(st, res.dir, logFile)
	logFile.Close()

	switch {
	case res.exitCode == 124:
		res.reason = fmt.Sprintf("timed out after %ds", timeout)
	case runErr != nil && res.exitCode < 0:
		res.reason = "the stage could not be started: " + runErr.Error()
	case res.exitCode != 0:
		res.reason = fmt.Sprintf("exit code %d", res.exitCode)
	}
	res.passed = res.exitCode == 0

	if res.passed {
		fmt.Fprintf(out, "✓ %s passed (%s)\n", st.name, formatDuration(res.duration))
	} else {
		fmt.Fprintf(errw, "✗ %s failed: %s (%s)\n", st.name, res.reason, formatDuration(res.duration))
	}
	return res
}

// withTimeoutShim makes the runner's `timeout` wrappers work on a machine
// without coreutils' timeout — macOS ships it as gtimeout, and a minimal
// container may not have it at all. The shim defines a `timeout` shell
// function ahead of the stage body: the real command when it exists, gtimeout
// when that is what the host has, and a pass-through otherwise (the caller
// warns once through timeoutWarning — a stage that silently loses its timeout
// can hang a local run for ever, so it must not be silent).
func withTimeoutShim(script string) string {
	const shim = `if ! command -v timeout >/dev/null 2>&1; then
  if command -v gtimeout >/dev/null 2>&1; then
    timeout() { gtimeout "$@"; }
  else
    timeout() { shift; "$@"; }
  fi
fi
`
	// Insert after the shebang, so the function exists before the stage body
	// uses it and the header stays what the runner renders.
	if i := strings.IndexByte(script, '\n'); i >= 0 {
		return script[:i+1] + shim + script[i+1:]
	}
	return shim + script
}

// describeWorkdir spells the directory a stage runs in, relative to the code
// directory when it is under it.
func describeWorkdir(workdir string) string {
	wd := strings.TrimSpace(workdir)
	if wd == "" {
		return ""
	}
	return " in " + wd
}

// stageDir is the artifact directory of one stage: <artifacts>/<kind>[-<case>].
// The name is the stage's identity, so a re-run overwrites its own output and
// never another stage's.
func (lr *localRun) stageDir(st *localStage) string {
	name := st.kind
	if st.caseName != "" {
		name += "-" + sanitizePathSegment(st.caseName)
	}
	return filepath.Join(lr.artDir, name)
}

// sanitizePathSegment makes a preset name safe as one directory component: a
// preset may be called anything ("heat/2d", "a b"), and the artifact path must
// stay inside the artifact directory.
func sanitizePathSegment(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "_"
	}
	return out
}

// copyArtifacts copies the stage's artifact files into dir, resolving relative
// paths against the stage's workdir exactly as the runner does on a remote
// host: the file is read where the command wrote it, and lands under its own
// base name in the artifact directory.
func (lr *localRun) copyArtifacts(st *localStage, dir string, logw io.Writer) {
	for _, rel := range st.artifacts {
		src := lr.resolveArtifactPath(rel, st.workdir)
		content, err := readCapped(src, int64(runner.MaxArtifactBytes))
		switch {
		case err != nil:
			fmt.Fprintf(logw, "\n[artifact] %s: %v; skipped\n", rel, err)
			continue
		case len(content) == 0:
			fmt.Fprintf(logw, "\n[artifact] %s: not found or empty; skipped\n", rel)
			continue
		}
		name := filepath.Base(src)
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			fmt.Fprintf(logw, "\n[artifact] %s: %v\n", rel, err)
			continue
		}
		fmt.Fprintf(logw, "\n[artifact] %s -> %s\n", rel, name)
	}
}

// resolveArtifactPath resolves one artifact path the way the runner does:
// absolute paths as they are, relative ones against the stage's workdir, which
// itself resolves against the code directory.
func (lr *localRun) resolveArtifactPath(art, workdir string) string {
	if filepath.IsAbs(art) {
		return art
	}
	base := lr.codeDir
	if wd := strings.TrimSpace(workdir); wd != "" {
		if filepath.IsAbs(wd) {
			base = wd
		} else {
			base = filepath.Join(lr.codeDir, strings.TrimPrefix(wd, "/"))
		}
	}
	return filepath.Join(base, art)
}

// readCapped reads a file, refusing anything over limit bytes (the runner's
// cap on a fetched artifact, so a huge file is reported instead of copied).
func readCapped(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, errors.New("is a directory")
	}
	if st.Size() > limit {
		return nil, fmt.Errorf("%d bytes, larger than the %d-byte cap", st.Size(), limit)
	}
	return io.ReadAll(io.LimitReader(f, limit))
}

// exitCodeOf extracts a command's exit status: 124 for a command killed by the
// script's own timeout wrapper (the runner's convention), -1 when the process
// never ran or was killed by a signal.
func exitCodeOf(cmd *exec.Cmd, err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		if code > 0 {
			return code
		}
		return -1 // killed by a signal
	}
	_ = cmd
	return -1
}

// formatDuration renders a stage's runtime the way the terminal reads it.
func formatDuration(d time.Duration) string {
	d = d.Round(time.Millisecond)
	switch {
	case d < time.Second:
		return d.String()
	case d < time.Minute:
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// report prints the summary and returns the exit code: 0 when every stage the
// run was supposed to execute passed, 1 otherwise.
func (lr *localRun) report(results []stageResult, out, errw io.Writer) int {
	fmt.Fprintf(out, "\nSummary\n")
	width := 0
	for i := range results {
		if n := len(results[i].stage); n > width {
			width = n
		}
	}
	var passed, failed, skipped int
	for i := range results {
		r := &results[i]
		mark, note := "✓", "passed"
		switch {
		case r.skipped:
			mark, note = "—", "skipped"
			skipped++
		case r.passed:
			passed++
		default:
			mark, note = "✗", "failed"
			failed++
		}
		fmt.Fprintf(out, "  %s %-*s  %-8s %8s", mark, width, r.stage, note, formatDuration(r.duration))
		if r.reason != "" && !r.skipped {
			fmt.Fprintf(out, "  %s", r.reason)
		} else if r.skipped {
			fmt.Fprintf(out, "  (%s)", r.reason)
		}
		if r.dir != "" {
			fmt.Fprintf(out, "  → %s", r.dir)
		}
		fmt.Fprintln(out)
	}
	fmt.Fprintf(out, "\n%d passed, %d failed, %d skipped — artifacts in %s\n", passed, failed, skipped, lr.artDir)
	if failed > 0 {
		return 1
	}
	return 0
}

// timeoutWarning says, once per run, that the host cannot enforce the stage
// timeouts the yaml asks for.
func timeoutWarning(errw io.Writer) {
	if _, err := exec.LookPath("timeout"); err == nil {
		return
	}
	if _, err := exec.LookPath("gtimeout"); err == nil {
		return
	}
	fmt.Fprintln(errw, "warning: this machine has no 'timeout' command (coreutils); "+
		"stage timeouts are not enforced in this run")
}

// splitAllowedEnv splits the runner's default allow-list into names, for the
// ScriptInput the local run builds (there is no environment row to ask).
func splitAllowedEnv(raw string) []string {
	return store.ParseAllowedEnvVars(raw)
}
