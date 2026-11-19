package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"md-builder/server/runner"
	"md-builder/server/store"
)

// TestManualYAMLApplyFilters covers the checkbox on the "run the yaml matrix"
// trigger: with applyFilters the ref is judged as a push to its branch (so the
// push-only regression stays out on a feature branch and runs on master),
// without it every stage runs whatever the yaml says. It also checks the root
// snapshot the task page reads its "why is this stage missing" from.
func TestManualYAMLApplyFilters(t *testing.T) {
	apiServer, s := newDispatchTestServer(t, filterYAML)
	if err := s.SaveSiteConfig(&store.SiteConfig{ID: 1,
		CodeRepo: "https://gitlab.com/group/code"}); err != nil {
		t.Fatal(err)
	}
	seedUser(t, s, "filteruser", "filter@example.com", "pw")
	seedDispatchEnv(t, s, "cpu-filter", "cpu", true)

	shas := map[string]string{
		"feature/x": "aaaa000000000000000000000000000000000001",
		"master":    "bbbb000000000000000000000000000000000002",
	}
	apiServer.Runner.ResolveRef = func(ctx context.Context, repoURL, ref string, creds *runner.GitCredentials) (string, error) {
		if sha, ok := shas[ref]; ok {
			return sha, nil
		}
		return "", nil
	}
	// The ref lookup that decides branch-vs-tag: these are branches.
	apiServer.Runner.RefNames = func(ctx context.Context, repoURL string, creds *runner.GitCredentials) ([]string, error) {
		return []string{"refs/heads/master", "refs/heads/feature/x"}, nil
	}

	mux := http.NewServeMux()
	apiServer.Register(mux)
	cookie := loginAndGetCookie(t, mux, "filteruser", "pw")
	post := func(body string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/jobs/manual-yaml", strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d, body %s", body, rec.Code, rec.Body.String())
		}
		out := map[string]any{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return out
	}

	// The checkbox is off: the feature branch runs the regression anyway.
	res := post(`{"ref":"feature/x"}`)
	if got := res["filtersApplied"]; got != false {
		t.Fatalf("filtersApplied = %v without the flag, want false", got)
	}
	if got := res["stagesFiltered"]; got != float64(0) {
		t.Fatalf("stagesFiltered = %v without the flag, want 0", got)
	}
	var featureCommit store.Commit
	if err := s.DB.Where("sha = ?", shas["feature/x"]).First(&featureCommit).Error; err != nil {
		t.Fatalf("commit row: %v", err)
	}
	detailEnv := dashboardTestEnv{server: apiServer, mux: mux, cookie: cookie}
	root := rootOfCommit(t, detailEnv, featureCommit.ID)
	if status := nodeStatusOf(t, detailEnv, root.ID)[store.TaskKindRegressionStage]; status == store.StatusIgnored {
		t.Fatalf("without the flag the regression must run, got %q", status)
	}

	// With the flag: the feature branch is a push to feature/x, so the
	// push-only regression is filtered out.
	res = post(`{"ref":"feature/x","applyFilters":true}`)
	if got := res["filtersApplied"]; got != true {
		t.Fatalf("filtersApplied = %v with the flag, want true", got)
	}
	if got := res["stagesFiltered"]; got != float64(1) {
		t.Fatalf("stagesFiltered = %v on a feature branch, want 1", got)
	}

	// And on master the same run keeps the regression.
	res = post(`{"ref":"master","applyFilters":true}`)
	if got := res["stagesFiltered"]; got != float64(0) {
		t.Fatalf("stagesFiltered = %v on master, want 0", got)
	}
}

// TestTaskDetailFilteredStages covers where the reason surfaces: the task
// detail of a root names every stage the filters kept out, with the sentence
// the yaml implies ("only push to master, develop; this is a push to
// feature/x"), so the graph page can explain a graph that is short.
func TestTaskDetailFilteredStages(t *testing.T) {
	env := newDashboardEnv(t)
	cfg, err := env.server.Store.GetSiteConfig()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	cfg.CodeRepo = "https://gitlab.example.com/group/md-code.git"
	if err := env.server.Store.SaveSiteConfig(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	commit := &store.Commit{
		Repo: "group/md-code", SHA: "ddd0001", Ref: "feature/x",
		Author: "alice", Event: store.CommitEventPush, PushedAt: time.Now(),
	}
	res := dispatchYAMLForTest(t, env, filterYAML, commit)
	if res.Err != nil {
		t.Fatalf("dispatch: %v", res.Err)
	}
	root := rootOfCommit(t, env, commit.ID)

	rec := env.authed(http.MethodGet, "/api/tasks/"+strconv.FormatInt(root.ID, 10), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("task detail: %d %s", rec.Code, rec.Body.String())
	}
	var detail struct {
		FilteredStages []struct {
			Stage  string `json:"stage"`
			Reason string `json:"reason"`
		} `json:"filteredStages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(detail.FilteredStages) != 1 || detail.FilteredStages[0].Stage != "regression" {
		t.Fatalf("filteredStages = %+v, want the regression", detail.FilteredStages)
	}
	if !strings.Contains(detail.FilteredStages[0].Reason, "only push to master, develop") ||
		!strings.Contains(detail.FilteredStages[0].Reason, "feature/x") {
		t.Fatalf("reason = %q, want the filter and the dispatch named", detail.FilteredStages[0].Reason)
	}

	// A commit row with no event filters nothing, so the field is absent.
	plain := &store.Commit{Repo: "group/md-code", SHA: "ddd0002", PushedAt: time.Now()}
	if err := env.server.Store.CreateCommit(plain); err != nil {
		t.Fatalf("create commit: %v", err)
	}
	env.server.Runner = &runner.Service{
		Store: env.server.Store,
		FetchYAML: func(ctx context.Context, codeRepoURL, atSHA string, creds *runner.GitCredentials) ([]byte, error) {
			return []byte(filterYAML), nil
		},
	}
	if res := env.server.Runner.DispatchForCommit(plain); res.Err != nil {
		t.Fatalf("plain dispatch: %v", res.Err)
	}
	plainRoot := rootOfCommit(t, env, plain.ID)
	rec = env.authed(http.MethodGet, "/api/tasks/"+strconv.FormatInt(plainRoot.ID, 10), "")
	if strings.Contains(rec.Body.String(), "filteredStages") {
		t.Fatalf("a dispatch with no filter context should carry no filteredStages: %s", rec.Body.String())
	}
}
