package runner

import (
	"fmt"
	"strings"

	"md-builder/server/store"
)

// Stage filters: which event and which branch a stage runs for.
//
// A stage (build, unit, performance, and the regression stage as a whole) may
// say:
//
//	regression:
//	  use: [heat, poisson]
//	  only:
//	    push:
//	      branches: [master, develop]
//	    merge_request:
//	      branches: [master]
//
// The shape follows GitHub Actions: the filter is per event, so a push and a
// merge request can name different branch lists. Inside one event the lists are
// alternatives (any of them matches); an event block is what makes the stage
// run for that event.
//
//   - no `only:` — the stage always runs (what every yaml written before this
//     field existed means);
//   - an `only:` naming one event — the stage runs only for that event: with a
//     `merge_request:` block alone it never runs on a push;
//   - an event block with no branches/tags — any branch of that event;
//   - `push:` matches `branches` against a branch push and `tags` against a tag
//     push (a tag push is reported as event "push" with Tag set, so one block
//     covers both, like Actions);
//   - `merge_request:` matches `branches` against the merge request's TARGET
//     branch — the branch the code would land on, which is what "run the long
//     regression only where it will be merged" means.
//
// A filtered stage is not run and is not part of that dispatch's graph: the
// dashboard shows the "—" of a stage the entry does not define, and the task
// page names the filter that kept it out (see StageNote). A filter on the build
// takes the stages behind it along, because they would otherwise run against a
// tree nobody built.

// StageFilter is the `only:` block of one stage. Nil means "no filter".
type StageFilter struct {
	Push         *EventFilter `yaml:"push,omitempty" json:"push,omitempty"`
	MergeRequest *EventFilter `yaml:"merge_request,omitempty" json:"mergeRequest,omitempty"`
}

// EventFilter narrows one event to a set of branches and/or tags. Empty lists
// never match: an event block exists to name what it accepts.
type EventFilter struct {
	// Branches are glob patterns of branch names (for a merge request, of the
	// target branch).
	Branches []string `yaml:"branches,omitempty" json:"branches,omitempty"`
	// Tags are glob patterns of tag names; push events only.
	Tags []string `yaml:"tags,omitempty" json:"tags,omitempty"`
}

// Filter event names. A tag push is reported as FilterEventPush with Tag set,
// which is why the yaml has a single push block for both.
const (
	FilterEventPush         = "push"
	FilterEventMergeRequest = "merge_request"
)

// FilterInput is what a stage filter is matched against: the event that
// dispatched the graph, and the branch or tag it concerns. A nil input means
// "do not filter" — a manual dispatch that types its own commands has no event,
// and neither has a request that only names a commit id.
//
// For a merge request, Branch is the TARGET branch (see StageFilter).
type FilterInput struct {
	Event  string // FilterEventPush | FilterEventMergeRequest
	Branch string // branch name (push), target branch (merge_request)
	Tag    string // tag name; set on a tag push, empty otherwise
}

// StageNote says why one stage is not part of this dispatch's graph.
type StageNote struct {
	Stage  string `json:"stage"`  // build | unit | performance | regression
	Reason string `json:"reason"` // "filtered: only push to master, develop; this is a push to feature/x"
}

// Empty reports whether the filter places no restriction at all.
func (f *StageFilter) Empty() bool {
	return f == nil || (f.Push == nil && f.MergeRequest == nil)
}

// validate checks one stage's filter at parse time. The matcher is deliberately
// lenient about a value it cannot use, so a typo has to be caught here or the
// restriction the operator wrote quietly disappears — the same reason
// validateWindow exists. where names the yaml position, like the other parse
// errors.
func (f *StageFilter) validate(where string) error {
	if f.Empty() {
		return nil
	}
	if f.Push != nil {
		if err := f.Push.validate(where + ": only.push"); err != nil {
			return err
		}
	}
	if f.MergeRequest != nil {
		if len(f.MergeRequest.Tags) > 0 {
			return fmt.Errorf("%s: only.merge_request: tags: is not supported — a merge request is about branches "+
				"(tags: belongs under only.push)", where)
		}
		if err := f.MergeRequest.validate(where + ": only.merge_request"); err != nil {
			return err
		}
	}
	return nil
}

// validate checks one event block: every pattern is non-empty and the block
// names at least one branch or tag (an empty block means nothing, which the
// operator almost certainly did not intend).
func (e *EventFilter) validate(where string) error {
	if len(e.Branches) == 0 && len(e.Tags) == 0 {
		return fmt.Errorf("%s: needs branches: (and/or tags:) — an empty block matches nothing; "+
			"omit only: to run the stage everywhere", where)
	}
	for _, list := range []struct {
		field    string
		patterns []string
	}{{"branches", e.Branches}, {"tags", e.Tags}} {
		for _, p := range list.patterns {
			if strings.TrimSpace(p) == "" {
				return fmt.Errorf("%s: %s: empty pattern", where, list.field)
			}
		}
	}
	return nil
}

// Matches reports whether a stage with this filter runs for the dispatch
// described by in. A nil filter or a nil input always matches.
func (f *StageFilter) Matches(in *FilterInput) bool {
	if f.Empty() || in == nil {
		return true
	}
	switch in.Event {
	case FilterEventPush:
		if f.Push == nil {
			return false
		}
		if in.Tag != "" {
			return matchAny(f.Push.Tags, in.Tag)
		}
		return matchAny(f.Push.Branches, in.Branch)
	case FilterEventMergeRequest:
		if f.MergeRequest == nil {
			return false
		}
		return matchAny(f.MergeRequest.Branches, in.Branch)
	}
	// An event the filter cannot speak about: a filter is a restriction, and a
	// restriction on an unknown event is not met.
	return false
}

// Reason is the sentence a filtered-out stage carries on the task page: what
// the filter wanted, and what the dispatch was.
func (f *StageFilter) Reason(in *FilterInput) string {
	if f.Empty() || in == nil {
		return ""
	}
	return "filtered: only " + f.describe() + "; this is " + describeInput(in)
}

// describe spells the filter the way the operator wrote it.
func (f *StageFilter) describe() string {
	var parts []string
	if f.Push != nil {
		parts = append(parts, describeEvent("push", f.Push))
	}
	if f.MergeRequest != nil {
		parts = append(parts, describeEvent("merge request", f.MergeRequest))
	}
	return strings.Join(parts, ", ")
}

// describeEvent renders one event block: "push to master, develop", "push of
// tag v*", or the unrestricted spellings when the pattern is "**".
func describeEvent(event string, e *EventFilter) string {
	var parts []string
	if len(e.Branches) > 0 {
		if len(e.Branches) == 1 && e.Branches[0] == "**" {
			parts = append(parts, event+" to any branch")
		} else {
			parts = append(parts, event+" to "+strings.Join(e.Branches, ", "))
		}
	}
	if len(e.Tags) > 0 {
		if len(e.Tags) == 1 && e.Tags[0] == "**" {
			parts = append(parts, event+" of any tag")
		} else {
			parts = append(parts, event+" of tag "+strings.Join(e.Tags, ", "))
		}
	}
	return strings.Join(parts, " or ")
}

// describeInput renders the dispatch: "a push to feature/x", "a tag push of
// v1.2.0", "a merge request into master".
func describeInput(in *FilterInput) string {
	switch in.Event {
	case FilterEventPush:
		switch {
		case in.Tag != "":
			return "a tag push of " + in.Tag
		case in.Branch != "":
			return "a push to " + in.Branch
		default:
			return "a push of an unnamed branch"
		}
	case FilterEventMergeRequest:
		if in.Branch != "" {
			return "a merge request into " + in.Branch
		}
		return "a merge request into an unnamed branch"
	}
	return "a dispatch with no event"
}

// matchAny reports whether any pattern matches name.
func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if matchBranch(p, name) {
			return true
		}
	}
	return false
}

// matchBranch matches a branch or tag name against a glob pattern: `*` matches
// any run of characters except "/", `**` any run including "/", `?` one
// character that is not "/", everything else is literal. The whole name has to
// match, so "release" never matches "release/1.2" — that is what "release/**"
// is for. This is the subset of GitHub Actions' filter syntax that names
// branches; the rest of it (ordering, negation, paths) is not implemented.
func matchBranch(pattern, name string) bool {
	return globMatch(pattern, name)
}

// globMatch is the recursive matcher behind matchBranch. Patterns and names are
// branch names: a handful of segments, so the recursion depth is bounded by the
// pattern and no memoisation is needed.
func globMatch(p, n string) bool {
	for len(p) > 0 {
		switch {
		case strings.HasPrefix(p, "**"):
			// A double star may swallow anything, slashes included. Consecutive
			// stars are one star, and a "/" right behind it is optional: "**/x"
			// matches "x" as well as "a/b/x", unless the pattern was written
			// "**//x".
			p = strings.TrimLeft(p, "*")
			if p == "" {
				return true
			}
			rest := strings.TrimPrefix(p, "/")
			for i := 0; i <= len(n); i++ {
				if globMatch(rest, n[i:]) {
					return true
				}
			}
			if rest == p {
				return false
			}
			return globMatch(rest, n)
		case p[0] == '*':
			p = p[1:]
			// A single star stops at a "/": it walks within one path segment.
			for i := 0; i <= len(n); i++ {
				if i > 0 && n[i-1] == '/' {
					return false
				}
				if globMatch(p, n[i:]) {
					return true
				}
			}
			return false
		case p[0] == '?':
			if n == "" || n[0] == '/' {
				return false
			}
			p, n = p[1:], n[1:]
		default:
			if n == "" || n[0] != p[0] {
				return false
			}
			p, n = p[1:], n[1:]
		}
	}
	return n == ""
}

// stageDecisions is what one dispatch decides about the four filterable stages,
// before the graph is built. Regression is decided as a whole: a preset is a
// command, not a schedule, so the cases follow the regression stage's filter.
type stageDecisions struct {
	build       bool
	unit        bool
	performance bool
	regression  bool
	notes       []StageNote // one per stage kept out by a filter
}

// decideStages evaluates an entry's stage filters against in. The build is the
// gate of the graph: a test stage behind a filtered-out build would run against
// a tree nobody built (and, because a test stage depends on build when it
// exists and on clone when it does not, would quietly go on to build nothing),
// so it is filtered with the build and says so. A stage's own filter reason
// wins over the inherited one: the operator that wrote both wants to read the
// filter they wrote.
func decideStages(entry *MergedEntry, in *FilterInput) stageDecisions {
	d := stageDecisions{build: true, unit: true, performance: true, regression: true}
	if entry == nil || in == nil {
		return d
	}

	// Each stage's own filter, in the order the stages appear in the graph. A
	// stage the entry does not define is not part of the decision.
	type stageFilter struct {
		name   string
		filter *StageFilter
	}
	stages := []stageFilter{{store.TaskKindBuild, entry.Build.Only}}
	if entry.Unit != nil {
		stages = append(stages, stageFilter{store.TaskKindUnit, entry.Unit.Only})
	}
	if entry.Performance != nil {
		stages = append(stages, stageFilter{store.TaskKindPerformance, entry.Performance.Only})
	}
	if len(entry.Regression) > 0 {
		stages = append(stages, stageFilter{store.TaskKindRegressionStage, entry.RegressionOnly})
	}

	// kept records which stages their own filter allows: the graft below has
	// to tell "the build took it down" from "it was already out".
	kept := map[string]bool{}
	for _, s := range stages {
		if s.filter.Matches(in) {
			kept[s.name] = true
			continue
		}
		d.set(s.name, false)
		d.notes = append(d.notes, StageNote{Stage: s.name, Reason: s.filter.Reason(in)})
	}

	if d.build {
		return d
	}
	// The build is out, so everything behind it is too. A stage that has a
	// filter of its own keeps the reason it already has.
	cause := "not run: the build stage does not run for this dispatch (" +
		strings.TrimPrefix(entry.Build.Only.Reason(in), "filtered: ") + ")"
	for _, name := range []string{
		store.TaskKindUnit, store.TaskKindPerformance, store.TaskKindRegressionStage,
	} {
		if !kept[name] {
			continue
		}
		d.set(name, false)
		d.notes = append(d.notes, StageNote{Stage: name, Reason: cause})
	}
	return d
}

// set records that a stage does not run in this dispatch.
func (d *stageDecisions) set(name string, run bool) {
	switch name {
	case store.TaskKindBuild:
		d.build = run
	case store.TaskKindUnit:
		d.unit = run
	case store.TaskKindPerformance:
		d.performance = run
	case store.TaskKindRegressionStage:
		d.regression = run
	}
}
