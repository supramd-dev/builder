// Package runner implements the single-job execution pipeline: parse the
// md-builder.yaml test matrix from the code repository, generate the remote
// bash script, execute it over SSH and turn the line-protocol report into
// database rows.
package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"md-builder/server/store"
)

// ConfigVersion is the only supported md-builder.yaml schema version. A config
// naming any other version is refused; there is no compatibility path for older
// schema versions.
const ConfigVersion = 3

// MaxTimeoutSeconds is the hard per-command timeout cap (4h).
const MaxTimeoutSeconds = 4 * 3600

// DefaultTimeoutSeconds applies when neither defaults nor the entry set one.
const DefaultTimeoutSeconds = 3600

// EnvConfig is a test stage: unit, or one regression preset.
type EnvConfig struct {
	Command     CommandList   `yaml:"command" json:"command"`
	Description string        `yaml:"description,omitempty" json:"description,omitempty"` // preset label (regression presets)
	Workdir     string        `yaml:"workdir,omitempty" json:"workdir,omitempty"`         // relative to the code dir; empty = code dir
	Timeout     int           `yaml:"timeout,omitempty" json:"timeout,omitempty"`         // seconds; 0 = use default
	Artifacts   ArtifactPaths `yaml:"artifacts,omitempty" json:"artifacts,omitempty"`     // artifact files (gtest XML/JSON) the command produces and the runner fetches back
	// Window is the daily range in which this stage may START, "HH:MM-HH:MM"
	// (see store.ParseWindow). Empty = any time. A stage outside its window
	// waits, still pending, until the window opens — the window gates the
	// start, never a stage already running. Read in the site timezone.
	Window string `yaml:"window,omitempty" json:"window,omitempty"`
	// Only is the stage filter: which events and branches it runs for (see
	// filter.go). Nil = every dispatch, the behavior before the field existed.
	// A stage the filter keeps out is not part of that dispatch's graph at all.
	Only *StageFilter `yaml:"only,omitempty" json:"only,omitempty"`
}

// CommandList is a stage command that may be one command or several. The
// yaml form accepts a scalar string or a list of strings; the commands run
// in order and stop at the first failure — a non-zero exit skips the
// remaining commands and fails the stage with that exit code. A
// multi-line scalar (yaml `|` block) stays a single command.
//
//	command: "ctest -L unit"
//	command: ["make data", "ctest -L unit"]
type CommandList []string

// UnmarshalYAML accepts a scalar command or a list of commands.
func (c *CommandList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Value == "" && node.Tag == "!!null" {
			*c = nil
			return nil
		}
		*c = CommandList{node.Value}
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := node.Decode(&list); err != nil {
			return err
		}
		*c = CommandList(list)
		return nil
	default:
		return fmt.Errorf("command must be a string or a list of strings")
	}
}

// UnmarshalJSON accepts a single string or a list (legacy snapshots stored
// one string).
func (c *CommandList) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "null" || s == "" {
		*c = nil
		return nil
	}
	if s[0] == '[' {
		var list []string
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		*c = CommandList(list)
		return nil
	}
	var one string
	if err := json.Unmarshal(data, &one); err != nil {
		return err
	}
	*c = CommandList{one}
	return nil
}

// MarshalJSON emits the list form (one command → a one-element list keeps
// the shape stable).
func (c CommandList) MarshalJSON() ([]byte, error) {
	list := []string(c)
	if list == nil {
		list = []string{}
	}
	return json.Marshal(list)
}

// Clean returns the commands trimmed, with empties dropped (a list entry
// may be an empty line from yaml block scalars).
func (c CommandList) Clean() CommandList {
	out := make(CommandList, 0, len(c))
	for _, s := range c {
		if v := strings.TrimSpace(s); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// String joins the commands with " && " for contexts that need one line
// (display, the manual-dispatch default).
func (c CommandList) String() string {
	return strings.Join(c.Clean(), " && ")
}

// IsEmpty reports whether no non-blank command is set.
func (c CommandList) IsEmpty() bool {
	return len(c.Clean()) == 0
}

// ArtifactPaths is a list of artifact file paths. A run (or a single case)
// can produce several of them, so the yaml/JSON form accepts either one
// scalar path or a list:
//
//	artifacts: "build/test_detail.xml"
//	artifacts: ["build/test_detail.xml", "build/extra.json"]
type ArtifactPaths []string

// UnmarshalYAML accepts a scalar path or a list of paths.
func (r *ArtifactPaths) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Value == "" && node.Tag == "!!null" {
			*r = nil
			return nil
		}
		*r = ArtifactPaths{node.Value}
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := node.Decode(&list); err != nil {
			return err
		}
		*r = list
		return nil
	default:
		return fmt.Errorf("artifacts must be a path or a list of paths")
	}
}

// UnmarshalJSON accepts a scalar path or a list of paths (legacy snapshots
// and API bodies stored a single string).
func (r *ArtifactPaths) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "null" || s == "" {
		*r = nil
		return nil
	}
	if s[0] == '[' {
		var list []string
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		*r = list
		return nil
	}
	var one string
	if err := json.Unmarshal(data, &one); err != nil {
		return err
	}
	*r = ArtifactPaths{one}
	return nil
}

// MarshalJSON emits the list form (one file → a one-element list keeps the
// shape stable).
func (r ArtifactPaths) MarshalJSON() ([]byte, error) {
	list := []string(r)
	if list == nil {
		list = []string{}
	}
	return json.Marshal(list)
}

// Clean returns the paths trimmed, deduplicated, with empties dropped.
func (r ArtifactPaths) Clean() ArtifactPaths {
	seen := map[string]bool{}
	out := make(ArtifactPaths, 0, len(r))
	for _, p := range r {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// BuildConfig describes the build stage of an entry. Like the test stages,
// the command is a CommandList: one command or several, run in order and
// stopping at the first failure.
type BuildConfig struct {
	Command     CommandList   `yaml:"command,omitempty" json:"command,omitempty"`         // one build command or a list
	Description string        `yaml:"description,omitempty" json:"description,omitempty"` // human label stored with every build run
	Workdir     string        `yaml:"workdir,omitempty" json:"workdir,omitempty"`         // command workdir; empty = code dir
	Artifacts   ArtifactPaths `yaml:"artifacts,omitempty" json:"artifacts,omitempty"`     // files the build produces and the runner fetches back (stored as-is; never parsed for counts)
	// Window is the daily range in which the build may START (same spelling
	// and meaning as the test stages' window): a nightly build window keeps a
	// whole entry — build and everything behind it — out of the machines by
	// day. Empty = any time.
	Window string `yaml:"window,omitempty" json:"window,omitempty"`
	// Only filters the build stage (see filter.go). Filtering the build takes
	// the stages behind it along: they would otherwise run against a tree
	// nobody built.
	Only *StageFilter `yaml:"only,omitempty" json:"only,omitempty"`
}

// RegressionUse is the matrix entry's regression stanza: it references
// presets by name instead of inlining commands. Empty use = every preset;
// disable drops named cases from the used set.
type RegressionUse struct {
	Use         []string `yaml:"use,omitempty" json:"use,omitempty"`
	Disable     []string `yaml:"disable,omitempty" json:"disable,omitempty"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"` // label of the regression stage as a whole (stored on the parent run)
	// Window is the daily range in which every case of this entry may START
	// (see EnvConfig.Window). A preset may carry a window of its own, which
	// wins for that case: the entry-level one is the default for the cases
	// that do not say. Empty = any time.
	Window string `yaml:"window,omitempty" json:"window,omitempty"`
	// Only filters the regression stage as a whole: every selected case runs,
	// or none does (see filter.go). Selecting which presets run is what
	// use/disable is for; this is about the schedule.
	Only *StageFilter `yaml:"only,omitempty" json:"only,omitempty"`
}

// EntryConfig is one matrix entry, before defaults are merged in.
type EntryConfig struct {
	Tags        []string          `yaml:"tags" json:"tags"`
	Description string            `yaml:"description,omitempty" json:"description,omitempty"`
	Env         map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	// Variables is the entry's variable templates (see MergedEntry.Variables):
	// unlike Env, whose values are literals, a variable's value may reference
	// other variables, the built-in MD_* variables and the host environment
	// variables the site allow-lists.
	Variables map[string]string `yaml:"variables,omitempty" json:"variables,omitempty"`
	Build     BuildConfig       `yaml:"build,omitempty" json:"build,omitempty"`
	Unit      *EnvConfig        `yaml:"unit,omitempty" json:"unit,omitempty"`
	// Performance is the benchmark stage: one command, run like unit (after
	// the build), whose artifact files are kept verbatim as series data rather
	// than parsed for counts. A window is what keeps a load-sensitive
	// benchmark off the machines during the day.
	Performance *EnvConfig     `yaml:"performance,omitempty" json:"performance,omitempty"`
	Regression  *RegressionUse `yaml:"regression,omitempty" json:"regression,omitempty"`
	Timeout     int            `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

// rawConfig mirrors md-builder.yaml before defaults merging.
type rawConfig struct {
	Version  int                   `yaml:"version"`
	Defaults *EntryConfig          `yaml:"defaults,omitempty"`
	Presets  map[string]*EnvConfig `yaml:"presets,omitempty"` // shared regression cases
	Matrix   []EntryConfig         `yaml:"matrix"`
}

// RegressionCase is one effective regression case of a merged entry: a
// preset selected by the entry's use/disable, resolved to its final command,
// workdir, timeout and artifact files. Each becomes its own sub-task.
type RegressionCase struct {
	Name        string        `json:"name"` // preset name
	Description string        `json:"description,omitempty"`
	Command     CommandList   `json:"command"`
	Workdir     string        `json:"workdir,omitempty"`
	Timeout     int           `json:"timeout"`
	Artifacts   ArtifactPaths `json:"artifacts,omitempty"`
	Window      string        `json:"window,omitempty"` // preset's window, else the entry's regression.window
}

// MergedEntry is an entry with defaults applied — the config snapshot stored
// on a job and used to generate the remote script.
type MergedEntry struct {
	Tags        []string          `json:"tags"`
	Description string            `json:"description,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	// Variables are exported by every stage script of the entry, like Env, but
	// their values are expanded first: $MD_* built-ins, other variables of the
	// entry, and the host environment variables the site allow-lists expand;
	// anything else stays literal (with a warning in the task log). A variable
	// is exported after the environment's setup script, so it can build on what
	// that script exports.
	Variables   map[string]string `json:"variables,omitempty"`
	Build       BuildConfig       `json:"build"`
	Unit        *EnvConfig        `json:"unit,omitempty"`
	Performance *EnvConfig        `json:"performance,omitempty"`
	// RegressionDescription is the label of the regression stage as a whole
	// (the entry's regression.description); each case carries its own
	// Description from the preset.
	RegressionDescription string `json:"regressionDescription,omitempty"`
	// RegressionOnly is the regression stage's filter (see filter.go): every
	// case runs, or none does.
	RegressionOnly *StageFilter     `json:"regressionOnly,omitempty"`
	Regression     []RegressionCase `json:"regression,omitempty"`
	Timeout        int              `json:"timeout"`
}

// ParseConfig parses and validates md-builder.yaml. The returned entries are
// defaults-merged and ready for environment matching.
func ParseConfig(data []byte) ([]MergedEntry, error) {
	// Strict decoding: unknown fields (e.g. the removed build.generator /
	// cmake_flags / threads) must fail loudly instead of being ignored.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var raw rawConfig
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parse md-builder.yaml: %w", err)
	}
	if raw.Version != ConfigVersion {
		return nil, fmt.Errorf("md-builder.yaml: version must be %d, got %d", ConfigVersion, raw.Version)
	}
	if len(raw.Matrix) == 0 {
		return nil, fmt.Errorf("md-builder.yaml: matrix must not be empty")
	}
	for name, p := range raw.Presets {
		if p == nil || p.Command.IsEmpty() {
			return nil, fmt.Errorf("md-builder.yaml: preset %q needs a command", name)
		}
		if err := validateWindow("preset "+name+".window", p.Window); err != nil {
			return nil, err
		}
		if p.Only != nil {
			return nil, fmt.Errorf("md-builder.yaml: preset %q: only: is not allowed on a preset — "+
				"a filter decides whether the regression stage runs at all, so it belongs on the "+
				"matrix entry's regression block", name)
		}
	}
	if raw.Defaults != nil {
		if err := validateWindows("defaults", raw.Defaults); err != nil {
			return nil, err
		}
		if err := validateFilters("defaults", raw.Defaults); err != nil {
			return nil, err
		}
	}

	seen := map[string]bool{}
	out := make([]MergedEntry, 0, len(raw.Matrix))
	for i := range raw.Matrix {
		entry := raw.Matrix[i]
		if len(entry.Tags) == 0 {
			return nil, fmt.Errorf("md-builder.yaml: matrix entry %d has no tags", i+1)
		}
		if entry.Unit == nil && entry.Regression == nil && entry.Performance == nil {
			return nil, fmt.Errorf("md-builder.yaml: matrix entry %d defines none of unit, performance or regression", i+1)
		}
		if entry.Unit != nil && entry.Unit.Command.IsEmpty() {
			return nil, fmt.Errorf("md-builder.yaml: matrix entry %d has unit without a command", i+1)
		}
		if entry.Performance != nil && entry.Performance.Command.IsEmpty() {
			return nil, fmt.Errorf("md-builder.yaml: matrix entry %d has performance without a command", i+1)
		}
		if err := validateWindows(fmt.Sprintf("matrix entry %d", i+1), &entry); err != nil {
			return nil, err
		}
		if err := validateFilters(fmt.Sprintf("matrix entry %d", i+1), &entry); err != nil {
			return nil, err
		}
		if entry.Build.Command.IsEmpty() && (raw.Defaults == nil || raw.Defaults.Build.Command.IsEmpty()) {
			return nil, fmt.Errorf("md-builder.yaml: matrix entry %d: build requires a command (entry or defaults.build)", i+1)
		}

		tags := normalizeTagList(entry.Tags)
		key := strings.Join(tags, ",")
		if seen[key] {
			return nil, fmt.Errorf("md-builder.yaml: duplicate matrix entry tags [%s]", key)
		}
		seen[key] = true

		merged, err := mergeDefaults(raw.Defaults, raw.Presets, &entry, tags)
		if err != nil {
			return nil, err
		}
		if err := validateVariables(&merged, i+1); err != nil {
			return nil, err
		}
		if merged.Unit == nil && merged.Performance == nil && len(merged.Regression) == 0 {
			return nil, fmt.Errorf("md-builder.yaml: matrix entry %d resolves to no stage (unit and performance missing, regression selects no preset)", i+1)
		}
		out = append(out, merged)
	}
	return out, nil
}

// expandRegression resolves the entry's use/disable against the presets into
// the effective ordered case list. Empty use selects every preset (name
// order for determinism); disable drops named cases from the selection.
//
// A case's command timeout resolves like every other command's: the preset's
// own timeout, else the matrix entry's timeout, else the defaults' one, else
// the package default. The graph builder only falls back to the entry for a
// case left at zero, so resolving without the entry here would silently mask
// the entry's timeout (a case of an entry with `timeout: 60` would keep the
// hour-long default).
func expandRegression(presets map[string]*EnvConfig, use *RegressionUse, defaults, entry *EntryConfig) ([]RegressionCase, error) {
	if use == nil {
		return nil, nil
	}

	names := use.Use
	if len(names) == 0 {
		for name := range presets {
			names = append(names, name)
		}
		sort.Strings(names)
	}
	disabled := map[string]bool{}
	for _, d := range use.Disable {
		disabled[strings.TrimSpace(d)] = true
	}

	var cases []RegressionCase
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if disabled[name] {
			continue
		}
		p, ok := presets[name]
		if !ok || p == nil {
			return nil, fmt.Errorf("md-builder.yaml: regression.use references unknown preset %q", name)
		}
		c := RegressionCase{
			Name:        name,
			Description: p.Description,
			Command:     p.Command,
			Workdir:     p.Workdir,
			Timeout:     p.Timeout,
			Artifacts:   p.Artifacts,
			Window:      p.Window,
		}
		// The entry's regression.window is the default for every case it
		// selects; a preset that carries its own window keeps it (a single
		// benchmark-like case may need the night while the rest run by day).
		if c.Window == "" && use != nil {
			c.Window = use.Window
		}
		if c.Timeout == 0 {
			c.Timeout = defaultTimeoutFor(defaults, entry)
		}
		if c.Timeout > MaxTimeoutSeconds {
			c.Timeout = MaxTimeoutSeconds
		}
		cases = append(cases, c)
	}
	// disable entries naming a preset NOT in the used set are still valid
	// (they are no-ops), but a disable of an unknown name hints at a typo.
	for _, d := range use.Disable {
		d = strings.TrimSpace(d)
		if _, ok := presets[d]; !ok && d != "" {
			return nil, fmt.Errorf("md-builder.yaml: regression.disable references unknown preset %q", d)
		}
	}
	return cases, nil
}

// validateWindows checks every window of one entry (or of the defaults block)
// at parse time. The scheduler reads a window it cannot parse as "any time"
// — it refuses to park a stage on a value it does not understand — so a typo
// left unchecked here would silently drop the restriction the file asked for.
// where names the yaml position, like the other parse errors.
func validateWindows(where string, entry *EntryConfig) error {
	if err := validateWindow(where+": build.window", entry.Build.Window); err != nil {
		return err
	}
	if entry.Unit != nil {
		if err := validateWindow(where+": unit.window", entry.Unit.Window); err != nil {
			return err
		}
	}
	if entry.Performance != nil {
		if err := validateWindow(where+": performance.window", entry.Performance.Window); err != nil {
			return err
		}
	}
	if entry.Regression != nil {
		if err := validateWindow(where+": regression.window", entry.Regression.Window); err != nil {
			return err
		}
	}
	return nil
}

// validateFilters checks every stage filter of one entry (or of the defaults
// block) at parse time, for the same reason validateWindows does: an
// unreadable filter would otherwise silently mean "run everywhere".
func validateFilters(where string, entry *EntryConfig) error {
	if err := entry.Build.Only.validate(where + ": build"); err != nil {
		return fmt.Errorf("md-builder.yaml: %w", err)
	}
	if entry.Unit != nil {
		if err := entry.Unit.Only.validate(where + ": unit"); err != nil {
			return fmt.Errorf("md-builder.yaml: %w", err)
		}
	}
	if entry.Performance != nil {
		if err := entry.Performance.Only.validate(where + ": performance"); err != nil {
			return fmt.Errorf("md-builder.yaml: %w", err)
		}
	}
	if entry.Regression != nil {
		if err := entry.Regression.Only.validate(where + ": regression"); err != nil {
			return fmt.Errorf("md-builder.yaml: %w", err)
		}
	}
	return nil
}

// validateWindow checks one window field: empty means "any time", anything
// else must parse as a daily range.
func validateWindow(where, raw string) error {
	if _, err := store.ParseWindow(raw); err != nil {
		return fmt.Errorf("md-builder.yaml: %s: %v", where, err)
	}
	return nil
}

// validateVariables checks one merged entry's variables: the names have to be
// usable as shell identifiers (or the generated script would not parse) and
// must not collide with the built-in MD_* variables or with an env variable of
// the same entry, and the references between variables must not form a cycle.
// entryNo is the 1-based matrix position, used in the error text like the
// other parse errors.
func validateVariables(m *MergedEntry, entryNo int) error {
	if len(m.Variables) == 0 {
		return nil
	}
	names := make([]string, 0, len(m.Variables))
	for name := range m.Variables {
		if !IsEnvName(name) {
			return fmt.Errorf("md-builder.yaml: matrix entry %d: variables: %q is not a valid shell identifier", entryNo, name)
		}
		if strings.HasPrefix(name, ReservedVarPrefix) {
			return fmt.Errorf("md-builder.yaml: matrix entry %d: variables: %q is reserved (the %s prefix belongs to md-builder's own variables)",
				entryNo, name, ReservedVarPrefix)
		}
		if _, both := m.Env[name]; both {
			return fmt.Errorf("md-builder.yaml: matrix entry %d: %q is defined in both env and variables (env values are literal, variables values expand) — keep it in one of them",
				entryNo, name)
		}
		names = append(names, name)
	}
	sort.Strings(names)

	// Variables are exported in dependency order, so a cycle has no answer:
	// refuse it here instead of shipping a script whose values depend on the
	// export order.
	const (
		unvisited = 0
		onStack   = 1
		finished  = 2
	)
	state := make(map[string]int, len(m.Variables))
	var stack []string
	var visit func(name string) error
	visit = func(name string) error {
		switch state[name] {
		case onStack:
			return fmt.Errorf("md-builder.yaml: matrix entry %d: variables reference each other in a cycle: %s",
				entryNo, strings.Join(append(append([]string{}, stack[indexOf(stack, name):]...), name), " -> "))
		case finished:
			return nil
		}
		state[name] = onStack
		stack = append(stack, name)
		for _, ref := range scanVarRefs(m.Variables[name]) {
			if _, isVar := m.Variables[ref.name]; !isVar {
				continue // a built-in or a host variable: not part of the graph
			}
			if err := visit(ref.name); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		state[name] = finished
		return nil
	}
	for _, name := range names {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

// indexOf returns the position of name in stack (0 when absent, which cannot
// happen for a cycle: the name is always on the stack when its own visit
// reports one).
func indexOf(stack []string, name string) int {
	for i, s := range stack {
		if s == name {
			return i
		}
	}
	return 0
}

// mergeDefaults applies defaults onto an entry: env maps are merged key-wise
// (entry wins), scalars are taken from the entry when set, and the
// regression use/disable is expanded against the presets.
func mergeDefaults(defaults *EntryConfig, presets map[string]*EnvConfig, entry *EntryConfig, tags []string) (MergedEntry, error) {
	m := MergedEntry{
		Tags:        tags,
		Description: entry.Description,
		Unit:        entry.Unit,
		Performance: entry.Performance,
	}
	if m.Unit != nil {
		c := *m.Unit
		m.Unit = &c
	}
	if m.Unit != nil && m.Unit.Workdir == "" && defaults != nil && defaults.Unit != nil {
		m.Unit.Workdir = defaults.Unit.Workdir
	}
	if m.Unit != nil && m.Unit.Timeout == 0 {
		m.Unit.Timeout = defaultTimeoutFor(defaults, entry)
	}
	if m.Unit != nil && m.Unit.Window == "" && defaults != nil && defaults.Unit != nil {
		m.Unit.Window = defaults.Unit.Window
	}
	// A filter merges like the window: the entry's own wins whole (there is no
	// key-wise merge of two event lists — half of each would be a schedule
	// nobody wrote).
	if m.Unit != nil && m.Unit.Only.Empty() && defaults != nil && defaults.Unit != nil {
		m.Unit.Only = defaults.Unit.Only
	}

	// The performance stage merges exactly like unit, from defaults.performance.
	if m.Performance != nil {
		c := *m.Performance
		m.Performance = &c
	}
	if m.Performance != nil && m.Performance.Workdir == "" && defaults != nil && defaults.Performance != nil {
		m.Performance.Workdir = defaults.Performance.Workdir
	}
	if m.Performance != nil && m.Performance.Timeout == 0 {
		m.Performance.Timeout = defaultTimeoutFor(defaults, entry)
	}
	if m.Performance != nil && m.Performance.Window == "" && defaults != nil && defaults.Performance != nil {
		m.Performance.Window = defaults.Performance.Window
	}
	if m.Performance != nil && m.Performance.Only.Empty() && defaults != nil && defaults.Performance != nil {
		m.Performance.Only = defaults.Performance.Only
	}

	var err error
	m.Regression, err = expandRegression(presets, entry.Regression, defaults, entry)
	if err != nil {
		return MergedEntry{}, err
	}
	if entry.Regression != nil {
		m.RegressionDescription = entry.Regression.Description
		m.RegressionOnly = entry.Regression.Only
	}
	if m.RegressionOnly.Empty() && defaults != nil && defaults.Regression != nil {
		m.RegressionOnly = defaults.Regression.Only
	}

	m.Env = map[string]string{}
	if defaults != nil {
		for k, v := range defaults.Env {
			m.Env[k] = v
		}
	}
	for k, v := range entry.Env {
		m.Env[k] = v
	}
	if len(m.Env) == 0 {
		m.Env = nil
	}

	// Variables merge the same way (the entry wins on conflicts), so a
	// defaults-level variable (say a shared build root) can be reused by every
	// entry while an entry overrides just the ones it needs.
	m.Variables = map[string]string{}
	if defaults != nil {
		for k, v := range defaults.Variables {
			m.Variables[k] = v
		}
	}
	for k, v := range entry.Variables {
		m.Variables[k] = v
	}
	if len(m.Variables) == 0 {
		m.Variables = nil
	}

	m.Timeout = defaultTimeoutFor(defaults, entry)

	build := entry.Build
	if defaults != nil {
		if build.Command.IsEmpty() {
			build.Command = defaults.Build.Command
		}
		if build.Description == "" {
			build.Description = defaults.Build.Description
		}
		if build.Workdir == "" {
			build.Workdir = defaults.Build.Workdir
		}
		if len(build.Artifacts) == 0 {
			build.Artifacts = defaults.Build.Artifacts
		}
		if build.Window == "" {
			build.Window = defaults.Build.Window
		}
		if build.Only.Empty() {
			build.Only = defaults.Build.Only
		}
	}
	m.Build = build
	return m, nil
}

// defaultTimeoutFor resolves the per-command timeout (seconds): entry's own
// value wins, else defaults.Timeout, else the package default. It caps at the
// hard maximum.
func defaultTimeoutFor(defaults *EntryConfig, entry *EntryConfig) int {
	t := 0
	if entry != nil {
		t = entry.Timeout
	}
	if t == 0 && defaults != nil {
		t = defaults.Timeout
	}
	if t == 0 {
		t = DefaultTimeoutSeconds
	}
	if t > MaxTimeoutSeconds {
		t = MaxTimeoutSeconds
	}
	return t
}

// resolveStageTimeout picks the stage's own timeout, else the entry/defaults
// top-level timeout, else the package default, capped at the hard max.
// sec is the stage's own resolved timeout (0 = fall through).
func resolveStageTimeout(sec int, entry *MergedEntry) int {
	if sec > 0 {
		if sec > MaxTimeoutSeconds {
			return MaxTimeoutSeconds
		}
		return sec
	}
	t := entry.Timeout
	if t == 0 {
		t = DefaultTimeoutSeconds
	}
	if t > MaxTimeoutSeconds {
		t = MaxTimeoutSeconds
	}
	return t
}

// ResolveStageTimeout is the exported form of resolveStageTimeout: a stage's
// own timeout, else the entry/defaults one, else the package default, capped
// at the hard maximum. The local `run` subcommand builds its stage list
// outside this package and needs the same answer the runner gives.
func ResolveStageTimeout(sec int, entry *MergedEntry) int { return resolveStageTimeout(sec, entry) }

// normalizeTagList trims, lowercases and dedups entry tags.
func normalizeTagList(tags []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

// MatchesTags reports whether an environment's tag set covers the entry tags
// (subset semantics; extra environment tags are fine).
func MatchesTags(envTags, entryTags []string) bool {
	have := map[string]bool{}
	for _, t := range envTags {
		have[strings.ToLower(strings.TrimSpace(t))] = true
	}
	for _, t := range entryTags {
		if !have[t] {
			return false
		}
	}
	return true
}

// PickEnvironment selects the environment to run an entry on, from the
// enabled candidates: the one whose tag set is the tightest superset of the
// entry tags (fewest unrelated tags), breaking ties by name. Returns nil when
// no candidate matches.
func PickEnvironment(entry MergedEntry, envs []store.TestEnvironment) *store.TestEnvironment {
	want := map[string]bool{}
	for _, t := range entry.Tags {
		want[t] = true
	}
	var best *store.TestEnvironment
	bestExtra := 0
	for i := range envs {
		env := &envs[i]
		if !MatchesTags(env.TagList(), entry.Tags) {
			continue
		}
		extra := 0
		for _, t := range env.TagList() {
			if !want[t] {
				extra++
			}
		}
		if best == nil || extra < bestExtra || (extra == bestExtra && env.Name < best.Name) {
			best = env
			bestExtra = extra
		}
	}
	return best
}

// SortedTagString joins tags with commas, display order.
func SortedTagString(tags []string) string {
	s := append([]string(nil), tags...)
	sort.Strings(s)
	return strings.Join(s, ",")
}
