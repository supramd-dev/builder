package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"md-builder/server/store"
)

// Task creation: reading the md-builder.yaml matrix at a commit and turning
// each matched entry into a task graph (root + sub-tasks). Shared by the
// GitLab webhook and the manual POST /api/jobs trigger.

// DispatchResult summarizes a dispatch run.
type DispatchResult struct {
	TasksCreated   int // number of task graphs (roots) created/requeued
	SubtasksTotal  int // total sub-task nodes across graphs
	EntriesSkipped int // entries with no matching environment
	// EntriesNothingToRun counts entries whose stages the yaml's filters all
	// kept out for this dispatch: they matched an environment, but nothing of
	// theirs is scheduled for this event or branch (see filter.go).
	EntriesNothingToRun int
	CommitCreated       bool // the commit row was newly inserted (false = deduplicated)
	Cancelled           int  // graphs of the earlier recordings of this revision dropped by the site's fork-cancel policy
	// StagesFiltered counts the stages the yaml's filters kept out of the
	// graphs this dispatch built (see filter.go): stages that would have run
	// for another event or branch, not stages the yaml does not define.
	StagesFiltered int
	// FiltersApplied reports whether the filters were consulted at all: a
	// dispatch with no event context (a commit id, no branch) runs everything,
	// and saying so is better than leaving the caller to guess why a stage it
	// expected to be filtered ran anyway.
	FiltersApplied bool
	Err            error
}

// ManualDispatch is a user-submitted test request: one repository (site
// config default when empty), an optional ref (HEAD when empty) and the
// stage commands (an empty stage is skipped), to run on the given
// environments.
type ManualDispatch struct {
	Repo                 string
	Ref                  string
	BuildCommand         string
	UnitCommand          string
	UnitArtifacts        ArtifactPaths // optional artifact paths for the unit command
	PerformanceCommand   string
	PerformanceArtifacts ArtifactPaths // optional artifact paths for the performance command
	RegressionCommand    string
	RegressionArtifacts  ArtifactPaths // optional artifact paths for the regression command
	EnvironmentIDs       []int64
	Username             string
}

// DispatchForCommit creates or requeues the task graphs for the given
// commit: the md-builder.yaml is fetched at that commit of the configured
// code repository, entries are matched to enabled environments by tags and
// one graph is created per entry. When the fetch or parse fails
// (unreachable repo, bad YAML), the commit stays recorded but no tasks are
// created; the error is surfaced to the caller and stored on the commit row
// (see recordDispatchOutcome).
//
// The work runs on its own context, not the request's: the caller here is a
// GitLab webhook, and GitLab gives up on the HTTP response after ten seconds.
// A dispatch that outlives that must still finish — the commit's columns would
// otherwise stay empty for a run that did nothing wrong. Only the fetch is
// bounded (Service.FetchTimeout).
func (s *Service) DispatchForCommit(commit *store.Commit) DispatchResult {
	return s.dispatchYAML(context.Background(), commit, store.TaskTriggerWebhook, filterInputForCommit(commit))
}

// filterInputForCommit derives the stage-filter context from a commit row: the
// event that recorded it and the branch it concerns. A merge request is matched
// on its target branch (the branch the code would land on); a push or a tag
// push on the branch or tag it carried.
//
// A row with no event — a re-dispatch from the UI by commit id — has no
// context to filter against, and nil makes every stage run: filtering silently
// is worse than not filtering, because the missing stage would look like a
// broken yaml rather than a decision.
func filterInputForCommit(commit *store.Commit) *FilterInput {
	if commit == nil {
		return nil
	}
	switch commit.Event {
	case store.CommitEventPush, store.CommitEventTagPush:
		if commit.Ref == "" {
			return nil
		}
		if commit.Event == store.CommitEventTagPush {
			return &FilterInput{Event: FilterEventPush, Branch: commit.Ref, Tag: commit.Ref}
		}
		return &FilterInput{Event: FilterEventPush, Branch: commit.Ref}
	case store.CommitEventMergeRequest:
		if commit.TargetBranch == "" {
			return nil
		}
		return &FilterInput{Event: FilterEventMergeRequest, Branch: commit.TargetBranch}
	}
	return nil
}

// DispatchForRef is the manual yaml-matrix trigger ("run the webhook flow
// on demand"): the ref (branch, tag, short/full SHA; empty = HEAD) is
// resolved against the site-configured code repository, recorded as a
// commit row under the site's repeated-commit policy — deduplicated like a
// webhook push by default, its own row when the policy forks — and the yaml
// matrix at that commit is dispatched exactly as the webhook would. Under the
// default policy, graphs are keyed by (commit, environment): re-triggering the
// same ref requeues the same graphs with fresh snapshots, so yaml/environment
// changes are picked up.
func (s *Service) DispatchForRef(ctx context.Context, ref string, applyFilters bool) (store.Commit, DispatchResult) {
	var commit store.Commit
	cfg, err := s.Store.GetSiteConfig()
	if err != nil {
		return commit, DispatchResult{Err: err}
	}
	repo := strings.TrimSpace(cfg.CodeRepo)
	if repo == "" {
		return commit, DispatchResult{Err: errors.New("site config has no code repository set")}
	}

	creds := &GitCredentials{AccessToken: cfg.AccessToken}
	sha, err := s.resolveRefBounded(ctx, repo, ref, creds)
	if err != nil {
		return commit, DispatchResult{Err: err}
	}

	commit = store.Commit{
		Repo:     store.RepoPath(repo),
		SHA:      sha,
		Ref:      strings.TrimSpace(ref),
		Author:   "manual",
		Message:  "manual yaml dispatch " + time.Now().UTC().Format("2006-01-02 15:04"),
		Event:    store.CommitEventManualYAML,
		PushedAt: time.Now(),
	}
	created, err := s.Store.RecordCommit(&commit, cfg.OverlapPolicy())
	if err != nil {
		return commit, DispatchResult{Err: err}
	}
	res := s.dispatchYAML(ctx, &commit, store.TaskTriggerManualYAML, s.manualFilterInput(ctx, repo, ref, creds, applyFilters))
	res.CommitCreated = created
	return commit, res
}

// manualFilterInput is the stage-filter context of a manual yaml dispatch. The
// operator chooses whether the run is judged against the yaml's stage filters
// ("run it as a push to this branch would run") or bypasses them ("run
// everything now"); the checkbox in the UI is that choice.
//
// Only a branch is a context this can honour: a tag ref is filtered as a push
// of that tag (which a filter with branches: never accepts, exactly as a real
// tag push would not), while a bare commit id has no branch at all, so it runs
// unfiltered and says so. An empty ref means the repository's default branch —
// the push a manual run is standing in for.
func (s *Service) manualFilterInput(ctx context.Context, repo, ref string, creds *GitCredentials, applyFilters bool) *FilterInput {
	if !applyFilters {
		return nil
	}
	ref = strings.TrimSpace(ref)
	switch {
	case ref == "":
		branch, err := s.resolveDefaultBranch(ctx, repo, creds)
		if err != nil || branch == "" {
			return nil // no branch to judge by: run unfiltered
		}
		return &FilterInput{Event: FilterEventPush, Branch: branch}
	case isFullSHA(ref) || looksLikeShortSHA(ref):
		// A commit id names no branch, and a filter is about branches: there is
		// nothing to judge it by.
		return nil
	case s.refIsTag(ctx, repo, ref, creds):
		return &FilterInput{Event: FilterEventPush, Branch: ref, Tag: ref}
	default:
		return &FilterInput{Event: FilterEventPush, Branch: ref}
	}
}

// looksLikeShortSHA reports whether ref could be an abbreviated commit id: hex
// only, of the length git accepts as an abbreviation. Such a ref may still be a
// branch ("deadbeef" is a legal branch name), which is why this only decides
// that the dispatcher cannot tell — and so filters are skipped rather than
// guessed at.
func looksLikeShortSHA(ref string) bool {
	if len(ref) < 7 || len(ref) > 40 {
		return false
	}
	for _, c := range ref {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

// refIsTag reports whether ref is advertised as a tag rather than a branch.
// A lookup failure answers false (treat it as a branch): the name already
// resolved to a commit a moment ago, so the repository is reachable, and the
// only cost of guessing "branch" wrongly is a filter that does not apply — the
// dispatch itself is unaffected.
func (s *Service) refIsTag(ctx context.Context, repoURL, ref string, creds *GitCredentials) bool {
	list := s.RefNames
	if list == nil {
		list = ListRefNames
	}
	names, err := list(ctx, repoURL, creds)
	if err != nil {
		return false
	}
	for _, n := range names {
		if n == "refs/tags/"+ref {
			return true
		}
		if n == "refs/heads/"+ref {
			return false
		}
	}
	return false
}

// resolveDefaultBranch resolves the repository's default branch — the branch
// a manual "run the matrix of HEAD" stands in for when stage filters are
// applied.
func (s *Service) resolveDefaultBranch(ctx context.Context, repoURL string, creds *GitCredentials) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.fetchTimeout())
	defer cancel()
	return DefaultBranch(ctx, repoURL, creds)
}

// dispatchYAML is the shared yaml-matrix dispatch: fetch md-builder.yaml at
// the commit, parse it, match entries to enabled environments and create
// one graph per entry, with the given trigger source.
func (s *Service) dispatchYAML(ctx context.Context, commit *store.Commit, trigger int, in *FilterInput) DispatchResult {
	res := DispatchResult{FiltersApplied: in != nil}
	// Whatever the outcome, it lands on the commit row: the dashboard has no
	// other way to say why a commit's columns are empty, and a re-dispatch
	// that succeeds must clear the message a previous attempt left.
	defer s.recordDispatchOutcome(commit, &res)

	cfg, err := s.Store.GetSiteConfig()
	if err != nil {
		res.Err = err
		return res
	}
	if cfg.CodeRepo == "" {
		res.Err = errors.New("site config has no code repository set")
		return res
	}

	// The fetch is the only network call in this path. Bound it so an
	// unreachable repository server fails with a recorded reason instead of
	// holding the dispatching goroutine indefinitely; a caller that already
	// has an earlier deadline keeps it.
	ctx, cancel := context.WithTimeout(ctx, s.fetchTimeout())
	defer cancel()

	creds := &GitCredentials{AccessToken: cfg.AccessToken}
	yamlBytes, err := s.FetchYAML(ctx, cfg.CodeRepo, commit.SHA, creds)
	if err != nil {
		res.Err = err
		return res
	}
	entries, err := ParseConfig(yamlBytes)
	if err != nil {
		res.Err = err
		return res
	}

	envs, err := s.Store.ListEnabledEnvironments()
	if err != nil {
		res.Err = err
		return res
	}

	for i := range entries {
		entry := entries[i]
		env := PickEnvironment(entry, envs)
		if env == nil {
			res.EntriesSkipped++
			continue
		}
		filtered, err := s.createGraph(commit, &entry, env, trigger, in)
		if errors.Is(err, ErrNothingToRun) {
			// The entry's stages are all scheduled for other events or branches:
			// not a failure, and not an entry that matched no environment either
			// — it is counted on its own so the matrix can tell "this commit
			// runs nothing here" from "no machine matched".
			res.EntriesNothingToRun++
			res.StagesFiltered += filtered
			continue
		}
		if err != nil {
			res.Err = err
			return res
		}
		res.StagesFiltered += filtered
		res.TasksCreated++
	}

	// The new work exists, so the site's repeated-commit policy may now drop
	// what the earlier recordings of this revision left unfinished (nothing,
	// unless the policy is fork-cancel — see cancelPriorWork). Deliberately
	// after the success above: a dispatch that created nothing is not a reason
	// to cancel a running test.
	if res.TasksCreated > 0 {
		res.Cancelled = s.cancelPriorWork(cfg, commit)
	}
	return res
}

// recordDispatchOutcome stores the dispatch result on the commit row: the
// error when one occurred, the reason when the yaml matched nothing, and an
// empty message when graphs were created (clearing an earlier attempt's).
// Storing is bookkeeping — a failure to store is logged, not returned: the
// dispatch result already carries the real error, and losing the note must
// not turn into a second failure.
func (s *Service) recordDispatchOutcome(commit *store.Commit, res *DispatchResult) {
	if commit == nil || commit.ID == 0 {
		return
	}
	msg := ""
	switch {
	case res.Err != nil:
		msg = res.Err.Error()
	case res.TasksCreated == 0 && res.EntriesSkipped > 0:
		// Not a failure — the yaml is fine — but it leaves the same empty
		// cells, and "no entry matched" is the answer to "why?".
		msg = fmt.Sprintf("md-builder.yaml: no entry matched an enabled environment "+
			"(all %d %s skipped)", res.EntriesSkipped, plural(res.EntriesSkipped, "entry", "entries"))
	case res.TasksCreated == 0 && res.EntriesNothingToRun > 0:
		// The stages exist but are scheduled for other events or branches: the
		// reason is the schedule, not a broken yaml, and the row it leaves empty
		// is correct — saying so beats leaving it unexplained.
		msg = fmt.Sprintf("md-builder.yaml: every stage of the matched %s is filtered out for this dispatch "+
			"(only: events/branches); nothing to run", plural(res.EntriesNothingToRun, "entry", "entries"))
	}
	if err := s.Store.SetCommitDispatchError(commit.ID, msg); err != nil {
		log.Printf("runner: commit %d: record dispatch outcome: %v", commit.ID, err)
		return
	}
	commit.DispatchError = msg
}

// plural picks the singular or plural form of a word for n.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// DispatchManual creates one task graph per requested environment for a
// user-submitted test: the repository is resolved to a commit (recorded in
// the commits table like a webhook push) and the manual stage commands are
// stored as the entry snapshot. Roots are marked TaskTriggerManual. The
// returned roots are ordered like the requested environments.
//
// A failure part-way through (environment 3 of 4 disabled, a graph that
// cannot be built) leaves the graphs already created and is recorded on the
// commit row, like the yaml path's errors: the environments that got no
// graph are exactly the ones the matrix cannot otherwise explain.
func (s *Service) DispatchManual(in ManualDispatch) (roots []*store.Task, err error) {
	// The commit is nil until one is recorded, so the failures before that
	// (no repository, unresolvable ref) leave nothing to annotate.
	var commit *store.Commit
	defer func() {
		s.recordDispatchOutcome(commit, &DispatchResult{Err: err, TasksCreated: len(roots)})
	}()

	cfg, err := s.Store.GetSiteConfig()
	if err != nil {
		return nil, err
	}
	repo := strings.TrimSpace(in.Repo)
	if repo == "" {
		repo = strings.TrimSpace(cfg.CodeRepo)
	}
	if repo == "" {
		return nil, errors.New("no repository given and the site config has no code repository set")
	}
	if len(in.EnvironmentIDs) == 0 {
		return nil, errors.New("no environment selected")
	}

	// The caller chooses repo; the site's token is only attached when that
	// repository is on the configured host (see CredsForRepo). The lookup is
	// bounded like the matrix read: the repository is the caller's, and this
	// runs on a request handler's goroutine.
	creds := CredsForRepo(cfg.CodeRepo, repo, cfg.AccessToken)
	sha, err := s.resolveRefBounded(context.Background(), repo, in.Ref, creds)
	if err != nil {
		return nil, err
	}

	// Record a fresh commit row per dispatch (unlike webhook pushes, which
	// deduplicate on (repo, sha)): each manual trigger gets its own matrix
	// row, so re-running the same SHA shows each attempt. The message
	// carries the time so same-SHA rows are distinguishable.
	now := time.Now()
	commit = &store.Commit{
		Repo:     store.RepoPath(repo),
		SHA:      sha,
		Ref:      strings.TrimSpace(in.Ref),
		Author:   in.Username,
		Message:  "manual test " + now.UTC().Format("2006-01-02 15:04"),
		Event:    store.CommitEventManual,
		PushedAt: now,
	}
	if err := s.Store.CreateCommit(commit); err != nil {
		return nil, err
	}

	roots = make([]*store.Task, 0, len(in.EnvironmentIDs))
	for _, envID := range in.EnvironmentIDs {
		env, err := s.Store.GetEnvironment(envID)
		if err != nil {
			return roots, fmt.Errorf("environment %d: %w", envID, err)
		}
		if !env.Enabled {
			return roots, fmt.Errorf("environment %s is disabled", env.Name)
		}
		root, err := s.createManualGraph(commit, env, in)
		if err != nil {
			return roots, err
		}
		roots = append(roots, root)
	}
	return roots, nil
}

// createManualGraph builds and persists one environment's graph from the
// manual stage commands: build, then the requested test stages — an empty
// stage command means that stage is skipped (the graph omits its node).
// The manual regression command becomes a single case named "regression".
// An existing root for the (commit, environment) pair is re-dispatched,
// mirroring the webhook requeue path.
func (s *Service) createManualGraph(commit *store.Commit, env *store.TestEnvironment, in ManualDispatch) (*store.Task, error) {
	entry := MergedEntry{
		Tags:    env.TagList(),
		Timeout: DefaultTimeoutSeconds,
		Build: BuildConfig{
			Command: CommandList{strings.TrimSpace(in.BuildCommand)},
		},
	}
	if cmd := strings.TrimSpace(in.UnitCommand); cmd != "" {
		entry.Unit = &EnvConfig{
			Command:   CommandList{cmd},
			Timeout:   DefaultTimeoutSeconds,
			Artifacts: in.UnitArtifacts.Clean(),
		}
	}
	if cmd := strings.TrimSpace(in.PerformanceCommand); cmd != "" {
		entry.Performance = &EnvConfig{
			Command:   CommandList{cmd},
			Timeout:   DefaultTimeoutSeconds,
			Artifacts: in.PerformanceArtifacts.Clean(),
		}
	}
	if cmd := strings.TrimSpace(in.RegressionCommand); cmd != "" {
		entry.Regression = []RegressionCase{{
			Name:      "regression",
			Command:   CommandList{cmd},
			Timeout:   DefaultTimeoutSeconds,
			Artifacts: in.RegressionArtifacts.Clean(),
		}}
	}

	// Nil filter input: the commands were typed by hand, so there is no event
	// and no branch for a yaml stage filter to judge — and the yaml is not even
	// read on this path.
	root, _, err := s.persistGraph(commit, &entry, env, store.TaskTriggerManual, nil)
	if err != nil {
		return nil, err
	}
	return root, nil
}

// createGraph persists one yaml entry's task graph (root + nodes) for the
// (commit, environment) pair with the given trigger source, and reports how
// many stages the entry's filters kept out (see filter.go).
func (s *Service) createGraph(commit *store.Commit, entry *MergedEntry, env *store.TestEnvironment, trigger int, in *FilterInput) (int, error) {
	_, notes, err := s.persistGraph(commit, entry, env, trigger, in)
	return len(notes), err
}

// persistGraph turns one merged entry into the task graph of one (commit,
// environment) pair and persists it.
//
// A re-dispatch reuses the pair's root and matches nodes by node key: the
// stages and cases the entry still defines are refreshed and re-armed (a new
// attempt each), the ones it no longer defines are retired with their runs,
// logs and artifacts kept as history (store.UpsertTaskGraph). Nothing is
// deleted, and every real node comes out of it with the attempt's pending
// run, so the matrix cell and the run page exist from dispatch time on.
func (s *Service) persistGraph(commit *store.Commit, entry *MergedEntry, env *store.TestEnvironment, trigger int, in *FilterInput) (*store.Task, []StageNote, error) {
	graph, notes, err := BuildTaskGraph(entry, in)
	if err != nil {
		return nil, notes, err
	}
	// The notes ride on the root snapshot: the task page is where a stage that
	// is missing from the graph gets explained, and the snapshot is the only
	// thing the page reads about the dispatch.
	entryJSON, err := json.Marshal(RootConfig{Entry: *entry, Filtered: notes, Event: in})
	if err != nil {
		return nil, nil, err
	}

	root := &store.Task{
		Kind:          store.TaskKindRoot,
		NodeKey:       store.TaskKindRoot,
		Name:          "test " + shortSHA(commit.SHA),
		CommitID:      commit.ID,
		EnvironmentID: env.ID,
		Tags:          SortedTagString(entry.Tags),
		Trigger:       trigger,
		Config:        string(entryJSON),
	}
	nodes := make([]store.TaskNode, len(graph))
	for i := range graph {
		g := graph[i]
		nodes[i] = store.TaskNode{
			Task: &store.Task{
				Kind:        g.Kind,
				NodeKey:     g.NodeKey,
				Name:        g.Name,
				Description: g.Description,
				Config:      g.Config,
				Window:      g.Window,
			},
			Deps:      g.Deps,
			ParentKey: g.ParentKey,
		}
	}
	if _, err := s.Store.UpsertTaskGraph(root, nodes); err != nil {
		return nil, nil, err
	}
	return root, notes, nil
}

// shortSHA abbreviates a commit id for display.
func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
