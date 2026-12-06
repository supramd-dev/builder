package performance

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"md-builder/server/store"
)

// fakeLoader is a Loader over fixed observations: the query and the object
// store are tested where they live (server/store), so the module's tests can
// feed it exactly the artifacts they mean to.
type fakeLoader struct {
	obs     []store.PerformanceObservation
	content map[int64]string
	readErr map[int64]error
	cfg     *store.SiteConfig
	// ownedEnvs is what OwnedEnvironmentCount answers, for the analyze
	// permission test.
	ownedEnvs int64

	reads int // how many artifacts were fetched, for the size-cap test
}

func (f *fakeLoader) ListPerformanceObservations(time.Time, int64, string, int) ([]store.PerformanceObservation, error) {
	return f.obs, nil
}

func (f *fakeLoader) ArtifactContent(_ context.Context, a *store.TestArtifact) ([]byte, error) {
	f.reads++
	if err := f.readErr[a.ID]; err != nil {
		return nil, err
	}
	return []byte(f.content[a.ID]), nil
}

// OwnedEnvironmentCount is the analyze route's permission test: zero unless a
// test says the caller owns an environment.
func (f *fakeLoader) OwnedEnvironmentCount(int64) (int64, error) { return f.ownedEnvs, nil }

func (f *fakeLoader) GetSiteConfig() (*store.SiteConfig, error) {
	if f.cfg == nil {
		return nil, store.ErrNotFound
	}
	return f.cfg, nil
}

// obs is one observation of a report artifact, identified by artifactID.
func obs(artifactID int64, envID int64, envName string, commitID int64, sha string, at time.Time) store.PerformanceObservation {
	return store.PerformanceObservation{
		Artifact:  store.TestArtifact{ID: artifactID, RunID: artifactID * 10, Name: "perf.json"},
		CommitID:  commitID,
		CommitSHA: sha,
		CommitAt:  at,
		EnvID:     envID,
		EnvName:   envName,
	}
}

// pointsOfJSON returns the API response's points of one metric, in order — the
// wire type, unlike pointsOf's domain type.
func pointsOfJSON(points []historyPointJSON, metric string) []historyPointJSON {
	out := make([]historyPointJSON, 0, len(points))
	for _, p := range points {
		if p.Metric == metric {
			out = append(out, p)
		}
	}
	return out
}

// pointsOf returns the points of one metric, in the history's order.
func pointsOf(points []Point, metric string) []Point {
	out := make([]Point, 0, len(points))
	for _, p := range points {
		if p.Metric == metric {
			out = append(out, p)
		}
	}
	return out
}

// benchFile builds a Google Benchmark JSON file with one case, dated at at,
// whose extra numeric column carries value.
func benchFile(at time.Time, caseName, extra string, value float64) string {
	number := strconv.FormatFloat(value, 'f', -1, 64)
	return `{"context":{"date":"` + at.Format(time.RFC3339) + `"},"benchmarks":[
		{"name":"` + caseName + `","real_time":` + number + `,"cpu_time":` + number +
		`,"time_unit":"ms","` + extra + `":` + number + `}]}`
}

// report builds a Google Benchmark JSON file with one case and one extra
// numeric metric, dated at at. A Google Benchmark entry writes its own time
// columns too; the fixture keeps them so the parsed report is the shape a real
// file produces (the history then has both, which is what the tests expect to
// see folded per metric).
func report(at time.Time, caseName, metric string, value float64) string {
	number := strconv.FormatFloat(value, 'f', -1, 64)
	return `{"context":{"date":"` + at.Format(time.RFC3339) + `"},"benchmarks":[
		{"name":"` + caseName + `","real_time":` + number + `,"cpu_time":` + number +
		`,"time_unit":"s","` + metric + `":` + number + `}]}`
}

func TestHistoryAggregatesRepeatedMeasurements(t *testing.T) {
	day := func(n int) time.Time {
		return time.Date(2026, 9, n, 12, 0, 0, 0, time.UTC)
	}
	loader := &fakeLoader{
		obs: []store.PerformanceObservation{
			obs(1, 1, "cpu-node-1", 100, "aaa", day(1)),
			obs(2, 1, "cpu-node-1", 100, "aaa", day(1)),
			obs(3, 1, "cpu-node-1", 101, "bbb", day(2)),
			obs(4, 2, "gpu-a100", 101, "bbb", day(2)),
		},
		content: map[int64]string{
			// Two measurements of the same commit: 10 and 20 -> median 15.
			1: report(day(1).Add(5*time.Minute), "nvt", "throughput", 10),
			2: report(day(1).Add(10*time.Minute), "nvt", "throughput", 20),
			3: report(day(2), "nvt", "throughput", 30),
			4: report(day(2), "nvt", "throughput", 40),
		},
	}

	h, err := New(loader, nil).History(context.Background(), Options{Since: day(1).AddDate(0, 0, -1)})
	if err != nil {
		t.Fatalf("history: %v", err)
	}

	// A Google Benchmark entry carries its own time columns, so each case has
	// three metrics (the one the fixture adds, plus time/real and time/cpu).
	// The fold is per metric: for each of them, (cpu, commit 100) folds two
	// measurements, (cpu, commit 101) and (gpu, commit 101) are one each.
	throughput := pointsOf(h.Points, "throughput")
	if len(throughput) != 3 {
		t.Fatalf("got %d throughput points, want 3: %+v", len(throughput), h.Points)
	}
	for _, metric := range []string{MetricRealTime, MetricCPUTime} {
		if got := pointsOf(h.Points, metric); len(got) != 3 {
			t.Fatalf("%s: %d points, want 3", metric, len(got))
		}
	}
	folded := throughput[0]
	if folded.Environment != "cpu-node-1" || folded.CommitID != 100 {
		t.Fatalf("points[0] = %+v, want the folded cpu point first", folded)
	}
	if folded.Value != 15 || folded.Samples != 2 {
		t.Fatalf("folded point = value %v samples %d, want 15 and 2", folded.Value, folded.Samples)
	}
	// The point sits at the later (median) of its two measurement times.
	if want := time.Date(2026, 9, 1, 12, 10, 0, 0, time.UTC); !folded.At.Equal(want) {
		t.Fatalf("folded At = %v, want %v", folded.At, want)
	}
	// The fixture's extra metric has no unit in the file, so it reads as a
	// plain count ("1") and defaults to higher-is-better.
	if folded.Unit != "1" || folded.Better != BetterHigher || folded.Case != "nvt" || folded.Metric != "throughput" {
		t.Fatalf("folded point lost its labels: %+v", folded)
	}
	if folded.SHA != "aaa" {
		t.Fatalf("folded SHA = %q", folded.SHA)
	}

	// Same case and metric as the folded point, so it comes next; then the
	// other environment.
	if throughput[1].Environment != "cpu-node-1" || throughput[1].Value != 30 {
		t.Fatalf("throughput[1] = %+v", throughput[1])
	}
	if throughput[2].Environment != "gpu-a100" || throughput[2].Value != 40 {
		t.Fatalf("throughput[2] = %+v", throughput[2])
	}
	// The time metrics are lower-is-better, in the file's unit.
	realTime := pointsOf(h.Points, MetricRealTime)
	if realTime[0].Unit != "s" || realTime[0].Better != BetterLower {
		t.Fatalf("time/real labels = %+v", realTime[0])
	}

	if len(h.Cases) != 1 || h.Cases[0].Name != "nvt" || len(h.Cases[0].Metrics) != 3 {
		t.Fatalf("cases = %+v", h.Cases)
	}
	info := map[string]MetricInfo{}
	for _, m := range h.Cases[0].Metrics {
		info[m.Name] = m
	}
	if m := info["throughput"]; m.Unit != "1" || m.Better != BetterHigher {
		t.Fatalf("throughput metric info = %+v", m)
	}
	if m := info[MetricRealTime]; m.Unit != "s" || m.Better != BetterLower {
		t.Fatalf("time/real metric info = %+v", m)
	}
	if len(h.Environments) != 2 || h.Environments[0].Name != "cpu-node-1" || h.Environments[1].Name != "gpu-a100" {
		t.Fatalf("environments = %+v", h.Environments)
	}
	if h.Truncated {
		t.Fatal("truncated without reaching the limit")
	}
}

func TestHistorySortsCasesAndMetrics(t *testing.T) {
	loader := &fakeLoader{
		obs: []store.PerformanceObservation{obs(1, 1, "cpu", 1, "a", time.Now())},
		content: map[int64]string{1: `{"context":{"date":"2026-09-01T08:00:00Z"},"benchmarks":[
			{"name":"zebra","real_time":1,"time_unit":"s","rate":2},
			{"name":"alpha","real_time":3,"time_unit":"s"}]}`},
	}
	h, err := New(loader, nil).History(context.Background(), Options{})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(h.Cases) != 2 || h.Cases[0].Name != "alpha" || h.Cases[1].Name != "zebra" {
		t.Fatalf("cases = %+v", h.Cases)
	}
	// Sorted by name: the extra column and the two time columns.
	metrics := h.Cases[1].Metrics
	names := make([]string, len(metrics))
	for i := range metrics {
		names[i] = metrics[i].Name
	}
	// The fixture entry has no cpu_time, so only the real time column and the
	// extra one are there.
	// Byte order, not locale order: "rate" < "time/real".
	want := []string{"rate", MetricRealTime}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("zebra metrics = %v, want %v", names, want)
	}
}

func TestHistoryDistinguishesNotReportsFromBrokenReports(t *testing.T) {
	loader := &fakeLoader{
		obs: []store.PerformanceObservation{
			obs(1, 1, "cpu", 1, "a", time.Now()), // a log: not a report
			obs(2, 1, "cpu", 1, "a", time.Now()), // claims schema 1, has no date
			obs(3, 1, "cpu", 1, "a", time.Now()), // a real report
		},
		content: map[int64]string{
			1: "make: nothing to be done\n",
			// Claims to be a report (it has a benchmarks array) and is
			// unusable: its entry has no name.
			2: `{"benchmarks":[{"real_time":1}]}`,
			3: `{"benchmarks":[{"name":"c","real_time":7,"time_unit":"s"}]}`,
		},
	}
	h, err := New(loader, nil).History(context.Background(), Options{})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	// The log is dropped in silence; the broken report is listed.
	if len(h.Ignored) != 1 {
		t.Fatalf("ignored = %+v, want only the broken report", h.Ignored)
	}
	ig := h.Ignored[0]
	if ig.ArtifactID != 2 || ig.RunID != 20 || ig.Name != "perf.json" {
		t.Fatalf("ignored entry = %+v", ig)
	}
	if !contains(ig.Reason, "has no name") {
		t.Fatalf("ignored reason = %q", ig.Reason)
	}
	// The readable report contributes its real_time point (the file declares
	// no cpu_time).
	points := pointsOf(h.Points, MetricRealTime)
	if len(points) != 1 || points[0].Value != 7 {
		t.Fatalf("points = %+v", h.Points)
	}
}

func TestHistorySkipsOversizedArtifactsBeforeReading(t *testing.T) {
	o := obs(1, 1, "cpu", 1, "a", time.Now())
	o.Artifact.Size = maxArtifactBytes + 1
	loader := &fakeLoader{
		obs:     []store.PerformanceObservation{o},
		content: map[int64]string{1: report(time.Now(), "c", "m", 1)},
	}
	h, err := New(loader, nil).History(context.Background(), Options{})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if loader.reads != 0 {
		t.Fatalf("the oversized artifact was fetched %d times", loader.reads)
	}
	if len(h.Ignored) != 1 || !contains(h.Ignored[0].Reason, "larger than") {
		t.Fatalf("ignored = %+v", h.Ignored)
	}
}

func TestHistoryReportsUnreadableArtifacts(t *testing.T) {
	loader := &fakeLoader{
		obs:     []store.PerformanceObservation{obs(1, 1, "cpu", 1, "a", time.Now())},
		readErr: map[int64]error{1: errors.New("bucket unreachable")},
	}
	h, err := New(loader, nil).History(context.Background(), Options{})
	if err != nil {
		t.Fatalf("a failing object read must not fail the whole page: %v", err)
	}
	if len(h.Ignored) != 1 || !contains(h.Ignored[0].Reason, "could not be read") {
		t.Fatalf("ignored = %+v", h.Ignored)
	}
	if len(h.Points) != 0 {
		t.Fatalf("points = %+v, want none", h.Points)
	}
}

func TestHistoryReportsTruncationAtTheLimit(t *testing.T) {
	loader := &fakeLoader{content: map[int64]string{}}
	for i := 0; i < maxObservations; i++ {
		loader.obs = append(loader.obs, obs(int64(i+1), 1, "cpu", 1, "a", time.Now()))
	}
	h, err := New(loader, nil).History(context.Background(), Options{})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if !h.Truncated {
		t.Fatal("expected truncated when the artifact limit is reached")
	}
	// Every fetched file was a log, so nothing is plotted — and an empty
	// history still carries empty lists, not nulls, for the JSON.
	if h.Ignored == nil || h.Cases == nil || h.Environments == nil || h.Points == nil {
		t.Fatalf("empty history has nil slices: %+v", h)
	}
}

func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}
