package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"md-builder/server/runner"
	"md-builder/server/store"
)

// filterYAML is a matrix whose unit stage runs everywhere and whose regression
// stage is scheduled for master/develop pushes only — the case the feature
// exists for.
const filterYAML = `version: 3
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
      use: [heat]
      only:
        push:
          branches: [master, develop]
`

// dispatchYAMLForTest dispatches the given yaml at a fresh commit row and
// returns the result, without going through a webhook.
func dispatchYAMLForTest(t *testing.T, env dashboardTestEnv, yaml string, commit *store.Commit) runner.DispatchResult {
	t.Helper()
	// newDashboardEnv leaves the server without a runner (its tests never
	// dispatch); a dispatch needs one, and the yaml is injected here.
	env.server.Runner = &runner.Service{
		Store: env.server.Store,
		FetchYAML: func(ctx context.Context, codeRepoURL, atSHA string, creds *runner.GitCredentials) ([]byte, error) {
			return []byte(yaml), nil
		},
	}
	if commit.Ref == "" {
		commit.Ref = "master"
	}
	if err := env.server.Store.CreateCommit(commit); err != nil {
		t.Fatalf("create commit: %v", err)
	}
	return env.server.Runner.DispatchForCommit(commit)
}

// TestDispatchFiltersStagesByEventAndBranch covers the webhook-side filtering:
// a commit row records the event and the branch, the dispatcher derives the
// filter context from it, and the regression stage of an entry appears or not
// accordingly.
//
// The dashboard side of the same thing is a matrix cell with no node — which is
// what these assertions check, through the graph the dispatch left behind.
func TestDispatchFiltersStagesByEventAndBranch(t *testing.T) {
	env := newDashboardEnv(t)
	// The dispatcher reads the matrix from the site's code repository.
	cfg, err := env.server.Store.GetSiteConfig()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	cfg.CodeRepo = "https://gitlab.example.com/group/md-code.git"
	if err := env.server.Store.SaveSiteConfig(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	// A push to a feature branch: the build and unit run, the regression does
	// not (its filter wants master/develop).
	feature := &store.Commit{
		Repo: "group/md-code", SHA: "fff0001", Ref: "feature/x",
		Author: "alice", Event: store.CommitEventPush, PushedAt: time.Now(),
	}
	res := dispatchYAMLForTest(t, env, filterYAML, feature)
	if res.Err != nil {
		t.Fatalf("feature push: %v", res.Err)
	}
	if !res.FiltersApplied {
		t.Fatalf("a push carries a branch: the filters should have been applied")
	}
	if res.StagesFiltered != 1 {
		t.Fatalf("feature push: %d stages filtered, want 1 (the regression)", res.StagesFiltered)
	}
	root := rootOfCommit(t, env, feature.ID)
	keys := nodeKeysOf(t, env, root.ID)
	for _, want := range []string{store.TaskKindBuild, store.TaskKindUnit} {
		if !keys[want] {
			t.Errorf("feature push: expected the %s node, got %v", want, keys)
		}
	}
	if keys[store.TaskKindRegressionStage] || keys["regression:heat"] {
		t.Errorf("feature push: the regression must be filtered out, got %v", keys)
	}
	// The reason is on the root snapshot, for the task page to render.
	if notes := filteredStagesOf(root); len(notes) != 1 || notes[0].Stage != store.TaskKindRegressionStage {
		t.Fatalf("feature push: filtered stages = %+v", notes)
	}

	// A push to master: everything runs.
	master := &store.Commit{
		Repo: "group/md-code", SHA: "mmm0001", Ref: "master",
		Author: "alice", Event: store.CommitEventPush, PushedAt: time.Now(),
	}
	res = dispatchYAMLForTest(t, env, filterYAML, master)
	if res.Err != nil {
		t.Fatalf("master push: %v", res.Err)
	}
	if res.StagesFiltered != 0 {
		t.Fatalf("master push: %d stages filtered, want none", res.StagesFiltered)
	}
	keys = nodeKeysOf(t, env, rootOfCommit(t, env, master.ID).ID)
	if !keys[store.TaskKindRegressionStage] || !keys["regression:heat"] {
		t.Fatalf("master push: the regression should run, got %v", keys)
	}

	// A merge request into master: the filter has no merge_request block, so the
	// regression stays out — the branch is "master" but the event is not a push.
	mr := &store.Commit{
		Repo: "group/md-code", SHA: "rrr0001", Ref: "feature/x", TargetBranch: "master",
		Author: "alice", Event: store.CommitEventMergeRequest, PushedAt: time.Now(),
	}
	res = dispatchYAMLForTest(t, env, filterYAML, mr)
	if res.Err != nil {
		t.Fatalf("merge request: %v", res.Err)
	}
	if res.StagesFiltered != 1 {
		t.Fatalf("merge request: %d stages filtered, want 1", res.StagesFiltered)
	}
	keys = nodeKeysOf(t, env, rootOfCommit(t, env, mr.ID).ID)
	if keys[store.TaskKindRegressionStage] {
		t.Fatalf("merge request: the regression is push-only and must not run, got %v", keys)
	}
}

// TestDispatchWithoutEventRunsEverything covers the other half of the rule: a
// commit row with no event and no branch (a re-dispatch by commit id) has no
// context to filter against, so every stage runs — and the result says the
// filters were not applied.
func TestDispatchWithoutEventRunsEverything(t *testing.T) {
	env := newDashboardEnv(t)
	cfg, err := env.server.Store.GetSiteConfig()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	cfg.CodeRepo = "https://gitlab.example.com/group/md-code.git"
	if err := env.server.Store.SaveSiteConfig(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	sha := &store.Commit{Repo: "group/md-code", SHA: "sss0001", PushedAt: time.Now()}
	// dispatchYAMLForTest fills Ref in; blank it again afterwards to model the
	// commit-id dispatch, which has neither event nor ref.
	env.server.Runner = &runner.Service{
		Store: env.server.Store,
		FetchYAML: func(ctx context.Context, codeRepoURL, atSHA string, creds *runner.GitCredentials) ([]byte, error) {
			return []byte(filterYAML), nil
		},
	}
	if err := env.server.Store.CreateCommit(sha); err != nil {
		t.Fatalf("create commit: %v", err)
	}
	res := env.server.Runner.DispatchForCommit(sha)
	if res.Err != nil {
		t.Fatalf("dispatch: %v", res.Err)
	}
	if res.FiltersApplied {
		t.Fatalf("a commit row with no event has no filter context")
	}
	if res.StagesFiltered != 0 {
		t.Fatalf("%d stages filtered, want none", res.StagesFiltered)
	}
	keys := nodeKeysOf(t, env, rootOfCommit(t, env, sha.ID).ID)
	if !keys[store.TaskKindRegressionStage] {
		t.Fatalf("nothing to judge it by: the regression should run, got %v", keys)
	}
}

// TestWebhookStoresTargetBranch covers the field the merge-request filter reads:
// GitLab sends it as object_attributes.target_branch, and the commit row keeps
// it next to source_branch.
func TestWebhookStoresTargetBranch(t *testing.T) {
	env := newDashboardEnv(t)
	cfg, err := env.server.Store.GetSiteConfig()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	cfg.CodeRepo = "https://gitlab.example.com/group/md-code.git"
	if err := env.server.Store.SaveSiteConfig(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	payload := `{
		"object_kind": "merge_request",
		"project": {"path_with_namespace": "group/md-code"},
		"user": {"name": "alice"},
		"object_attributes": {
			"action": "open",
			"title": "faster solver",
			"source_branch": "feature/fast",
			"target_branch": "develop",
			"last_commit": {"id": "abc123def456abc123def456abc123def456abcd", "message": "try"}
		}
	}`
	rec := postWebhook(t, env.mux, env.server.Store, payload, "X-Gitlab-Event", "Merge Request Hook")
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", rec.Code, rec.Body.String())
	}

	var commit store.Commit
	if err := env.server.Store.DB.Where("sha = ?", "abc123def456abc123def456abc123def456abcd").
		First(&commit).Error; err != nil {
		t.Fatalf("commit not recorded: %v", err)
	}
	if commit.Event != store.CommitEventMergeRequest {
		t.Fatalf("event = %q", commit.Event)
	}
	if commit.Ref != "feature/fast" {
		t.Fatalf("ref = %q, want the source branch", commit.Ref)
	}
	if commit.TargetBranch != "develop" {
		t.Fatalf("target branch = %q, want develop", commit.TargetBranch)
	}
}

// --- helpers ---

// rootOfCommit returns the root task of a commit's only graph.
func rootOfCommit(t *testing.T, env dashboardTestEnv, commitID int64) *store.Task {
	t.Helper()
	var root store.Task
	if err := env.server.Store.DB.Where("commit_id = ? AND kind = ?", commitID, store.TaskKindRoot).
		First(&root).Error; err != nil {
		t.Fatalf("root of commit %d: %v", commitID, err)
	}
	return &root
}

// nodeKeysOf returns the active node keys of a graph.
func nodeKeysOf(t *testing.T, env dashboardTestEnv, rootID int64) map[string]bool {
	t.Helper()
	nodes, err := env.server.Store.ListActiveNodes(rootID)
	if err != nil {
		t.Fatalf("nodes: %v", err)
	}
	out := make(map[string]bool, len(nodes))
	for i := range nodes {
		out[nodes[i].NodeKey] = true
	}
	return out
}
