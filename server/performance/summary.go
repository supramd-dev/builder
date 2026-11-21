package performance

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"md-builder/server/store"
)

// Analyzing the history: the Performance page can ask the server to fold the
// whole window into one file — every case's metrics, per environment, with the
// full point series and a few summary statistics — and keep it, so the result
// can be downloaded and read offline.
//
// The file is deliberately self-describing and versioned (schema 1), and it is
// built from exactly the aggregated points the live page plots: the same
// median folding, the same time stamps. What it adds is breadth (every case,
// not the one metric a chart is showing) and permanence (the artifacts it was
// built from may be swept one day; the file stays).
//
// The summary is a *file*, not a view: a second analysis of the same window
// produces a second file, and the list of files is the history of the
// analyses. That is what makes "what did we know in June, and what do we know
// now?" answerable — recomputing silently would erase the difference.

// SummarySchema is the version of the summary file format. A file of any other
// version is refused by name (never guessed at), on both sides: the server
// does not produce one, and the page does not chart one.
const SummarySchema = 1

// Summary is one analysis of the benchmark history: what window it covered,
// when it was made, and every case with its full point series.
type Summary struct {
	Schema      int                  `json:"schema"`
	GeneratedAt time.Time            `json:"generatedAt"`
	Window      SummaryWindow        `json:"window"`
	Truncated   bool                 `json:"truncated,omitempty"`
	Cases       []SummaryCase        `json:"cases"`
	Ignored     []SummaryIgnoredFile `json:"ignored,omitempty"`
}

// SummaryWindow says what the analysis read: the number of days back, and the
// single machine when one was asked for (0 / empty for every machine).
type SummaryWindow struct {
	Days            int       `json:"days"`
	Since           time.Time `json:"since"`
	EnvironmentID   int64     `json:"environmentId,omitempty"`
	EnvironmentName string    `json:"environment,omitempty"`
}

// SummaryCase is one benchmark case: its metrics, each with the environments
// that measured it.
type SummaryCase struct {
	Name    string          `json:"name"`
	Metrics []SummaryMetric `json:"metrics"`
}

// SummaryMetric is one metric of one case, with its unit and direction and the
// series per environment.
type SummaryMetric struct {
	Name         string             `json:"name"`
	Unit         string             `json:"unit"`
	Better       string             `json:"better"`
	Environments []SummaryEnvSeries `json:"environments"`
}

// SummaryEnvSeries is one environment's measurements of one metric: the points
// in time order, plus statistics computed over them.
type SummaryEnvSeries struct {
	EnvironmentID int64          `json:"environmentId"`
	Environment   string         `json:"environment"`
	Points        []SummaryPoint `json:"points"`
	Stats         SummaryStats   `json:"stats"`
}

// SummaryPoint is one measurement as the file keeps it: the aggregated point
// the page would have plotted (the median of that commit's measurements), with
// its identity so the file stands alone without the database.
type SummaryPoint struct {
	At       time.Time `json:"at"`
	CommitID int64     `json:"commitId"`
	SHA      string    `json:"sha"`
	Value    float64   `json:"value"`
	// Samples is how many measurements were folded into this point (a retry, a
	// re-run of the same commit).
	Samples int `json:"samples"`
}

// SummaryStats summarizes one series. It is context, not a verdict: the file
// carries the points, and these save the reader from recomputing the obvious.
type SummaryStats struct {
	Count  int      `json:"count"`
	First  *float64 `json:"first,omitempty"`
	Last   *float64 `json:"last,omitempty"`
	Min    *float64 `json:"min,omitempty"`
	Max    *float64 `json:"max,omitempty"`
	Median *float64 `json:"median,omitempty"`
	// Change is last-first, and ChangePercent the same relative to the first
	// value — the "did it get faster or slower over the window" answer, in the
	// metric's own unit. Absent when there is no first value to compare with
	// (a single point, or a zero baseline).
	Change        *float64 `json:"change,omitempty"`
	ChangePercent *float64 `json:"changePercent,omitempty"`
}

// SummaryIgnoredFile is one artifact the live page would also have listed as
// unreadable: carried into the file so a download that shows fewer points than
// expected can explain itself.
type SummaryIgnoredFile struct {
	ArtifactID int64  `json:"artifactId"`
	RunID      int64  `json:"runId"`
	Name       string `json:"name"`
	Reason     string `json:"reason"`
}

// Summarize folds a History into the summary file's shape.
func Summarize(h *History, window SummaryWindow, generatedAt time.Time) *Summary {
	out := &Summary{
		Schema:      SummarySchema,
		GeneratedAt: generatedAt.UTC(),
		Window:      window,
		Truncated:   h.Truncated,
		Cases:       []SummaryCase{},
	}
	for _, ig := range h.Ignored {
		out.Ignored = append(out.Ignored, SummaryIgnoredFile{
			ArtifactID: ig.ArtifactID,
			RunID:      ig.RunID,
			Name:       ig.Name,
			Reason:     ig.Reason,
		})
	}

	// The points arrive sorted by (case, metric, environment, time): fold them
	// into the nested shape in one pass, keeping that order.
	type metricKey struct{ name, unit, better string }
	type caseAcc struct {
		order   []metricKey
		metrics map[metricKey][]SummaryEnvSeries
		// envIndex keeps the per-metric environment list ordered by name, so
		// two runs of the analysis order the file identically.
		envIndex map[metricKey]map[int64]int
	}
	cases := map[string]*caseAcc{}
	caseOrder := []string{}

	for _, p := range h.Points {
		acc, ok := cases[p.Case]
		if !ok {
			acc = &caseAcc{
				metrics:  map[metricKey][]SummaryEnvSeries{},
				envIndex: map[metricKey]map[int64]int{},
			}
			cases[p.Case] = acc
			caseOrder = append(caseOrder, p.Case)
		}
		mk := metricKey{p.Metric, p.Unit, p.Better}
		series, seen := acc.metrics[mk]
		if !seen {
			acc.order = append(acc.order, mk)
			acc.envIndex[mk] = map[int64]int{}
		}
		idx, ok := acc.envIndex[mk][p.EnvironmentID]
		if !ok {
			idx = len(series)
			acc.envIndex[mk][p.EnvironmentID] = idx
			series = append(series, SummaryEnvSeries{
				EnvironmentID: p.EnvironmentID,
				Environment:   p.Environment,
				Points:        []SummaryPoint{},
			})
		}
		series[idx].Points = append(series[idx].Points, SummaryPoint{
			At:       p.At.UTC(),
			CommitID: p.CommitID,
			SHA:      p.SHA,
			Value:    p.Value,
			Samples:  p.Samples,
		})
		acc.metrics[mk] = series
	}

	sort.Strings(caseOrder)
	for _, name := range caseOrder {
		acc := cases[name]
		c := SummaryCase{Name: name, Metrics: []SummaryMetric{}}
		metOrder := append([]metricKey(nil), acc.order...)
		sort.Slice(metOrder, func(i, j int) bool { return metOrder[i].name < metOrder[j].name })
		for _, mk := range metOrder {
			series := acc.metrics[mk]
			for i := range series {
				sort.SliceStable(series[i].Points, func(a, b int) bool {
					return series[i].Points[a].At.Before(series[i].Points[b].At)
				})
				series[i].Stats = statsOf(series[i].Points)
			}
			sort.SliceStable(series, func(i, j int) bool { return series[i].Environment < series[j].Environment })
			c.Metrics = append(c.Metrics, SummaryMetric{
				Name:         mk.name,
				Unit:         mk.unit,
				Better:       mk.better,
				Environments: series,
			})
		}
		out.Cases = append(out.Cases, c)
	}
	return out
}

// statsOf computes one series' statistics. Values are read in the points'
// (time) order, so first/last and the change mean "the first measurement in
// the window" and "how far the latest one moved from it".
func statsOf(points []SummaryPoint) SummaryStats {
	st := SummaryStats{Count: len(points)}
	if len(points) == 0 {
		return st
	}
	values := make([]float64, len(points))
	for i, p := range points {
		values[i] = p.Value
	}
	first, last := values[0], values[len(values)-1]
	st.First, st.Last = &first, &last

	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	min, max := sorted[0], sorted[len(sorted)-1]
	med := medianSorted(sorted)
	st.Min, st.Max, st.Median = &min, &max, &med

	change := last - first
	st.Change = &change
	if first != 0 {
		pct := change / first * 100
		st.ChangePercent = &pct
	}
	return st
}

// SummaryJSON renders a summary as the file's bytes: indented, so the file is
// readable (and diffable) by a human as well as by a script.
func SummaryJSON(s *Summary) ([]byte, error) {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("render the performance summary: %w", err)
	}
	return append(b, '\n'), nil
}

// ParseSummary reads a summary file — the generated one the page downloads, or
// the one a user uploads to chart a history without reading the artifacts
// again. It validates what the page relies on: the schema, and that every
// metric has a unit and every point a time.
func ParseSummary(data []byte) (*Summary, error) {
	var s Summary
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("not a performance summary: %w", err)
	}
	if s.Schema != SummarySchema {
		return nil, fmt.Errorf("summary schema %d is not supported (this site reads %d)", s.Schema, SummarySchema)
	}
	if len(s.Cases) == 0 {
		return nil, fmt.Errorf("the summary holds no cases")
	}
	for _, c := range s.Cases {
		if c.Name == "" {
			return nil, fmt.Errorf("a case has no name")
		}
		if len(c.Metrics) == 0 {
			return nil, fmt.Errorf("case %q has no metrics", c.Name)
		}
		for _, m := range c.Metrics {
			if m.Name == "" {
				return nil, fmt.Errorf("case %q has a metric with no name", c.Name)
			}
			if m.Unit == "" {
				return nil, fmt.Errorf("case %q: metric %q has no unit", c.Name, m.Name)
			}
			for _, e := range m.Environments {
				for _, p := range e.Points {
					if p.At.IsZero() {
						return nil, fmt.Errorf("case %q: metric %q has a point without a time", c.Name, m.Name)
					}
				}
			}
		}
	}
	return &s, nil
}

// HistoryFromSummary turns a parsed summary back into the History shape the
// page already draws from, so a chart of an uploaded file needs no second code
// path: the points go through the same metric selector and the same traces.
func HistoryFromSummary(s *Summary) *History {
	h := &History{
		Since:     s.Window.Since,
		Truncated: s.Truncated,
		Cases:     []CaseInfo{},
		Points:    []Point{},
		Ignored:   []Ignored{},
	}
	for _, ig := range s.Ignored {
		h.Ignored = append(h.Ignored, Ignored{
			ArtifactID: ig.ArtifactID,
			RunID:      ig.RunID,
			Name:       ig.Name,
			Reason:     ig.Reason,
		})
	}
	for _, c := range s.Cases {
		info := CaseInfo{Name: c.Name, Metrics: []MetricInfo{}}
		for _, m := range c.Metrics {
			info.Metrics = append(info.Metrics, MetricInfo{Name: m.Name, Unit: m.Unit, Better: m.Better})
			for _, e := range m.Environments {
				for _, p := range e.Points {
					h.Points = append(h.Points, Point{
						Case:          c.Name,
						Metric:        m.Name,
						Unit:          m.Unit,
						Better:        m.Better,
						EnvironmentID: e.EnvironmentID,
						Environment:   e.Environment,
						At:            p.At,
						CommitID:      p.CommitID,
						SHA:           p.SHA,
						Samples:       p.Samples,
						Value:         p.Value,
					})
				}
			}
		}
		h.Cases = append(h.Cases, info)
	}
	_, h.Environments = summarize(h.Points)
	return h
}

// Analyze runs the analysis: read the window's history, fold it into a summary,
// drop the previous analysis and store the file. The returned record carries
// the new file's identity (id, key, size) so the caller can hand the client a
// download link.
//
// Replacing rather than accumulating is deliberate: the site has one analysis,
// the one that describes the history now. Several files of overlapping windows
// would leave a reader guessing which one is current, and the artifacts they
// were built from can be swept — keeping a stale file would keep a claim
// nobody can re-derive. A reader who wants to compare points in time
// downloads the file before regenerating it.
func (s *Service) Analyze(ctx context.Context, opts Options, span SummaryWindow, by string) (*store.PerformanceSummary, *Summary, error) {
	hist, err := s.History(ctx, opts)
	if err != nil {
		return nil, nil, err
	}
	generatedAt := time.Now()
	if span.EnvironmentID != 0 {
		for _, e := range hist.Environments {
			if e.ID == span.EnvironmentID {
				span.EnvironmentName = e.Name
				break
			}
		}
	}
	span.Since = hist.Since
	sum := Summarize(hist, span, generatedAt)
	content, err := SummaryJSON(sum)
	if err != nil {
		return nil, nil, err
	}

	// The previous analysis goes first: an upload that fails afterwards must
	// not leave two files claiming to be the current one.
	if _, err := s.Writer.DeletePerformanceSummaries(); err != nil {
		return nil, nil, err
	}

	rec := &store.PerformanceSummary{
		WindowDays:      span.Days,
		Since:           hist.Since,
		EnvironmentID:   span.EnvironmentID,
		EnvironmentName: span.EnvironmentName,
		Cases:           len(sum.Cases),
		Points:          len(hist.Points),
		GeneratedAt:     generatedAt,
		CreatedBy:       by,
	}
	if err := s.Writer.CreatePerformanceSummary(rec, content); err != nil {
		return nil, nil, err
	}
	return rec, sum, nil
}
