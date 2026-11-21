package performance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"md-builder/server/store"
)

// The analysis: folding a history into one summary file, replacing the
// previous analysis, and guarding who may do it.

// fakeWriter is a Writer over memory: it records what was stored so a test can
// assert the replace and the file's contents.
type fakeWriter struct {
	rows    []store.PerformanceSummary
	content map[int64][]byte
	nextID  int64
	deletes int
	failDel error
}

func newFakeWriter() *fakeWriter {
	return &fakeWriter{content: map[int64][]byte{}}
}

func (f *fakeWriter) CreatePerformanceSummary(rec *store.PerformanceSummary, b []byte) error {
	f.nextID++
	rec.ID = f.nextID
	rec.ObjectKey = "perf-summaries/" + time.Now().Format("150405.000000000") + ".json"
	rec.Size = int64(len(b))
	f.rows = append(f.rows, *rec)
	f.content[rec.ID] = b
	return nil
}

func (f *fakeWriter) DeletePerformanceSummaries() (int, error) {
	if f.failDel != nil {
		return 0, f.failDel
	}
	n := len(f.rows)
	f.rows = nil
	f.content = map[int64][]byte{}
	f.deletes++
	return n, nil
}

func (f *fakeWriter) ListPerformanceSummaries(limit int) ([]store.PerformanceSummary, error) {
	out := append([]store.PerformanceSummary(nil), f.rows...)
	sort.Slice(out, func(i, j int) bool { return out[i].GeneratedAt.After(out[j].GeneratedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeWriter) GetPerformanceSummary(id int64) (*store.PerformanceSummary, error) {
	for i := range f.rows {
		if f.rows[i].ID == id {
			return &f.rows[i], nil
		}
	}
	return nil, store.ErrNotFound
}

func (f *fakeWriter) PerformanceSummaryContent(_ context.Context, rec *store.PerformanceSummary) ([]byte, error) {
	b, ok := f.content[rec.ID]
	if !ok {
		return nil, store.ErrNotFound
	}
	return b, nil
}

// historyWith builds a History with the given measurements, already aggregated
// into points the way History would return them.
func historyWith(points ...Point) *History {
	h := &History{Points: points, Ignored: []Ignored{}}
	h.Cases, h.Environments = summarize(points)
	return h
}

func TestSummarizeFoldsPointsIntoTheFile(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	h := historyWith(
		// Two commits of one case/metric/machine, so stats have a first/last.
		Point{Case: "nvt", Metric: "throughput", Unit: "step/s", Better: BetterHigher,
			EnvironmentID: 2, Environment: "gpu-a100", At: t0, CommitID: 10, SHA: "aaa", Samples: 1, Value: 100},
		Point{Case: "nvt", Metric: "throughput", Unit: "step/s", Better: BetterHigher,
			EnvironmentID: 2, Environment: "gpu-a100", At: t0.Add(time.Hour), CommitID: 11, SHA: "bbb", Samples: 3, Value: 120},
		// Another case on another machine.
		Point{Case: "lj", Metric: "wall_time", Unit: "s", Better: BetterLower,
			EnvironmentID: 3, Environment: "cpu-1", At: t0, CommitID: 10, SHA: "aaa", Samples: 1, Value: 12.5},
	)
	h.Truncated = true
	h.Ignored = []Ignored{{ArtifactID: 7, RunID: 9, Name: "bad.json", Reason: "date is required"}}

	sum := Summarize(h, SummaryWindow{Days: 30, Since: t0}, time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))

	if sum.Schema != SummarySchema || !sum.Truncated {
		t.Fatalf("schema/truncated: %+v", sum)
	}
	if len(sum.Cases) != 2 || sum.Cases[0].Name != "lj" || sum.Cases[1].Name != "nvt" {
		t.Fatalf("cases = %+v", sum.Cases)
	}
	// Every case's metrics are there, with their unit and direction.
	lj := sum.Cases[0]
	if len(lj.Metrics) != 1 || lj.Metrics[0].Unit != "s" || lj.Metrics[0].Better != BetterLower {
		t.Fatalf("lj metrics = %+v", lj.Metrics)
	}
	// The series keeps every point, in time order, with its identity.
	nvt := sum.Cases[1].Metrics[0]
	if len(nvt.Environments) != 1 || nvt.Environments[0].Environment != "gpu-a100" {
		t.Fatalf("nvt environments = %+v", nvt.Environments)
	}
	pts := nvt.Environments[0].Points
	if len(pts) != 2 || pts[0].SHA != "aaa" || pts[1].Value != 120 || pts[1].Samples != 3 {
		t.Fatalf("points = %+v", pts)
	}
	// The statistics: count, first/last, change, and the median of two points.
	st := nvt.Environments[0].Stats
	if st.Count != 2 || st.First == nil || *st.First != 100 || st.Last == nil || *st.Last != 120 {
		t.Fatalf("stats = %+v", st)
	}
	if st.Change == nil || *st.Change != 20 {
		t.Fatalf("change = %v, want 20", st.Change)
	}
	if st.ChangePercent == nil || *st.ChangePercent != 20 {
		t.Fatalf("changePercent = %v, want 20", st.ChangePercent)
	}
	if st.Median == nil || *st.Median != 110 {
		t.Fatalf("median = %v, want 110", st.Median)
	}
	// The ignored files travel with the file, so a short chart explains itself.
	if len(sum.Ignored) != 1 || sum.Ignored[0].Reason != "date is required" {
		t.Fatalf("ignored = %+v", sum.Ignored)
	}
}

func TestSummaryFileRoundTrips(t *testing.T) {
	h := historyWith(
		Point{Case: "nvt", Metric: "throughput", Unit: "step/s", Better: BetterHigher,
			EnvironmentID: 2, Environment: "gpu", At: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
			CommitID: 1, SHA: "abc", Value: 5},
	)
	sum := Summarize(h, SummaryWindow{Days: 7}, time.Now())
	b, err := SummaryJSON(sum)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(b), `"schema": 1`) {
		t.Fatalf("the file should name its schema:\n%s", b)
	}
	back, err := ParseSummary(b)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// Re-rendering the parsed file reproduces the bytes: the file is the
	// contract, not the objects it was built from.
	b2, err := SummaryJSON(back)
	if err != nil {
		t.Fatalf("re-render: %v", err)
	}
	if string(b) != string(b2) {
		t.Fatalf("round trip differs:\n%s\n---\n%s", b, b2)
	}

	// And it turns back into the shape the page draws: same points, same
	// selectors.
	hist := HistoryFromSummary(back)
	if len(hist.Points) != 1 || hist.Points[0].Value != 5 {
		t.Fatalf("history points = %+v", hist.Points)
	}
	if len(hist.Cases) != 1 || hist.Cases[0].Metrics[0].Unit != "step/s" {
		t.Fatalf("history cases = %+v", hist.Cases)
	}
	if len(hist.Environments) != 1 || hist.Environments[0].Name != "gpu" {
		t.Fatalf("history environments = %+v", hist.Environments)
	}
}

func TestParseSummaryRejectsBadFiles(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"not json", "nope", "not a performance summary"},
		{"wrong schema", `{"schema":2,"cases":[{"name":"a","metrics":[{"name":"m","unit":"s"}]}]}`, "not supported"},
		{"no cases", `{"schema":1,"cases":[]}`, "no cases"},
		{"no unit", `{"schema":1,"cases":[{"name":"a","metrics":[{"name":"m"}]}]}`, "no unit"},
		{"point without time", `{"schema":1,"cases":[{"name":"a","metrics":[{"name":"m","unit":"s","environments":[{"points":[{}]}]}]}]}`, "without a time"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseSummary([]byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// --- the HTTP side ---

// analyzerServer builds a module over fixed history and a fake writer, with a
// caller lookup returning user.
func analyzerServer(t *testing.T, user *store.User, envs int64) (*Service, *fakeWriter, http.Handler) {
	t.Helper()
	// Two reports of one case, a day apart: the analysis has two points.
	t1 := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	t2 := t1.Add(24 * time.Hour)
	loader := &fakeLoader{
		obs: []store.PerformanceObservation{
			obs(1, 1, "gpu", 10, "aaa", t1),
			obs(2, 1, "gpu", 11, "bbb", t2),
		},
		content: map[int64]string{
			1: report(t1, "nvt", "throughput", 100),
			2: report(t2, "nvt", "throughput", 110),
		},
	}
	loader.ownedEnvs = envs
	w := newFakeWriter()
	svc := New(loader, w)
	mux := http.NewServeMux()
	svc.Register(mux, func(next http.HandlerFunc) http.HandlerFunc { return next },
		func(*http.Request) (*store.User, bool) { return user, user != nil })
	return svc, w, mux
}

func TestAnalyzeReplacesThePreviousAnalysis(t *testing.T) {
	admin := &store.User{Username: "root", Role: store.RoleAdmin}
	_, w, mux := analyzerServer(t, admin, 0)

	// First analysis: one file, one case, two points.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/performance/analyze", strings.NewReader(`{"days":30}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("analyze: %d %s", rec.Code, rec.Body.String())
	}
	var first struct {
		Summary struct {
			ID         int64  `json:"id"`
			Cases      int    `json:"cases"`
			Points     int    `json:"points"`
			Download   string `json:"downloadPath"`
			WindowDays int    `json:"windowDays"`
			CreatedBy  string `json:"createdBy"`
		} `json:"summary"`
		Points int `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	// Two reports x one case x three metrics (the fixture's extra column plus
	// Google Benchmark's two time columns).
	if first.Summary.ID != 1 || first.Summary.Points != 6 || first.Summary.Cases != 1 {
		t.Fatalf("first analysis = %+v", first)
	}
	if first.Summary.WindowDays != 30 || first.Summary.CreatedBy != "root" {
		t.Fatalf("window/author = %+v", first.Summary)
	}
	if !strings.HasSuffix(first.Summary.Download, "/download") {
		t.Fatalf("download path = %q", first.Summary.Download)
	}
	if len(w.rows) != 1 {
		t.Fatalf("rows after the first analysis = %d", len(w.rows))
	}

	// The file downloads with the case inside it.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, first.Summary.Download, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("download: %d %s", rec.Code, rec.Body.String())
	}
	// The report() fixture writes unit "s"; what matters is that the case and
	// its measurements made it into the downloaded file.
	if !strings.Contains(rec.Body.String(), `"nvt"`) || !strings.Contains(rec.Body.String(), `"value": 110`) {
		t.Fatalf("download body = %s", rec.Body.String())
	}

	// A second analysis replaces the first: still one row, a new id, and the
	// old id is gone.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/performance/analyze", strings.NewReader(`{"days":90}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("second analyze: %d %s", rec.Code, rec.Body.String())
	}
	if len(w.rows) != 1 || w.rows[0].ID == first.Summary.ID {
		t.Fatalf("the second analysis should have replaced the first, rows = %+v (deletes %d)", w.rows, w.deletes)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/performance/summaries/"+strconv.FormatInt(first.Summary.ID, 10), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("the replaced summary should be gone, got %d", rec.Code)
	}

	// The list has exactly the current one.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/performance/summaries", nil))
	var list struct {
		Summaries []struct {
			ID int64 `json:"id"`
		} `json:"summaries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Summaries) != 1 || list.Summaries[0].ID != w.rows[0].ID {
		t.Fatalf("list = %+v, want the current analysis only", list.Summaries)
	}
}

func TestAnalyzePermission(t *testing.T) {
	t.Run("a reader may not replace the analysis", func(t *testing.T) {
		reader := &store.User{Username: "reader", Role: store.RoleUser}
		_, w, mux := analyzerServer(t, reader, 0) // owns no environment

		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/performance/analyze", strings.NewReader(`{}`)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d %s", rec.Code, rec.Body.String())
		}
		if len(w.rows) != 0 {
			t.Fatal("a refused analysis must not store anything")
		}
	})

	t.Run("an environment owner may", func(t *testing.T) {
		owner := &store.User{Username: "owner", Role: store.RoleUser}
		_, w, mux := analyzerServer(t, owner, 1)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/performance/analyze", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d %s", rec.Code, rec.Body.String())
		}
		if len(w.rows) != 1 {
			t.Fatalf("rows = %d", len(w.rows))
		}
	})

	t.Run("without a caller lookup the route refuses", func(t *testing.T) {
		loader := &fakeLoader{content: map[int64]string{}}
		w := newFakeWriter()
		mux := http.NewServeMux()
		New(loader, w).Register(mux, func(next http.HandlerFunc) http.HandlerFunc { return next }, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/performance/analyze", strings.NewReader(`{}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d", rec.Code)
		}
	})

	t.Run("the read routes need no permission", func(t *testing.T) {
		reader := &store.User{Username: "reader", Role: store.RoleUser}
		_, _, mux := analyzerServer(t, reader, 0)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/performance/summaries", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
	})
}

func TestAnalyzeFailureKeepsNothing(t *testing.T) {
	admin := &store.User{Username: "root", Role: store.RoleAdmin}
	_, w, mux := analyzerServer(t, admin, 0)
	w.failDel = errors.New("bucket unreachable")

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/performance/analyze", strings.NewReader(`{}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d %s", rec.Code, rec.Body.String())
	}
	if len(w.rows) != 0 {
		t.Fatal("a failed replace must not leave a half-written analysis")
	}
}
