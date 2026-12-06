// Package performance reads the benchmark reports a performance stage stores
// and turns them into the history the performance page plots.
//
// A `performance:` stage stores each of its artifact files as a series
// artifact, verbatim: the runner does not interpret them. What makes one of
// those files a *report* is its own content — the Google Benchmark JSON
// format, the one `--benchmark_format=json` writes:
//
//	{
//	  "context": {"date": "2026-11-21T22:41:45+08:00", "host_name": "…", …},
//	  "benchmarks": [
//	    {"name": "BM_EamHash/0", "run_name": "BM_EamHash/0",
//	     "label": "force", "iterations": 200, "real_time": 56.7, "cpu_time": 56.7,
//	     "time_unit": "ms", "atom_steps/s": 282007.4, "atoms": 16000}
//	  ]
//	}
//
// The translation into this package's terms is the only interpretation it
// does, and it is deliberately conservative:
//
//   - one benchmark entry is one **case**, named by its `name`;
//   - Google Benchmark's own columns (`real_time`, `cpu_time` in `time_unit`)
//     become metrics: "time/real" and "time/cpu", where a LOWER value is
//     better (that is what a benchmark is usually run to reduce);
//   - a numeric extra field (`atom_steps/s`, `atoms`, `ns/day`, …) becomes a
//     metric of the same name with unit "1" — the file gives no unit, and
//     inventing one would be worse than leaving it out. A field whose name
//     already reads as a rate (`…/s`) and whose values are not times is taken
//     as higher-is-better; everything else is reported without a direction
//     stated (higher is the default, and the chart labels it as such);
//   - `error_occurred` entries are failures, not measurements: they are kept
//     on the report as `Failed` and never become a point;
//   - repeated runs of one case within one file (`repetitions` / several
//     `repetition_index`) are separate entries; the history folds them by
//     (case, metric, environment, commit) like any other repeated measurement.
//
// The module is self-contained on purpose: schema, parsing, aggregation and
// the HTTP route all live in this package, and the host server only wires it
// up (`performance.New(store, store).Register(mux, api.AuthMiddleware,
// api.CallerFrom)`). Its one dependency on the rest of the server is the
// narrow Loader interface below.
package performance

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Metric directions: whether a larger value is a better result.
const (
	BetterHigher = "higher" // the default
	BetterLower  = "lower"
)

// Report-size limits. A report is written by the benchmark itself, so these
// only have to be generous enough for real benchmarks and small enough that
// one file cannot flood the page: a benchmark binary's JSON with hundreds of
// cases is far past what a chart is worth reading, and the limits are
// reported (not silently applied).
const (
	maxCases         = 500
	maxMetrics       = 50
	maxCaseNameLen   = 128
	maxMetricNameLen = 64
	maxUnitLen       = 32
)

// ErrNotReport is returned for files that do not claim to be a benchmark
// report at all: plain text (a log), a JSON document without a `benchmarks`
// array (a *.plotly.json figure, a benchmark's own config dump). The caller
// ignores them silently — an artifact of a performance run is not necessarily
// a measurement. A file that *does* claim to be a report and is malformed
// returns an ordinary error, which is surfaced.
var ErrNotReport = errors.New("not a performance report")

// Google Benchmark's own metric names. The time_unit from the file is appended
// ("time/real (ms)"), so a report measured in milliseconds and one measured in
// nanoseconds are visibly different axes rather than a silent factor of a
// million.
const (
	MetricRealTime = "time/real"
	MetricCPUTime  = "time/cpu"
)

// Metric is one measurement of one case: its value, the unit the value is in
// (the y-axis label of the chart it ends up on) and which way is better.
type Metric struct {
	Name   string
	Value  float64
	Unit   string
	Better string
}

// Case is one named benchmark case and its metrics. Cases within a report are
// kept in the order the file wrote them; metrics are sorted by name.
type Case struct {
	Name    string
	Metrics []Metric
}

// Failed is a benchmark entry the binary reported as an error: it has no
// measurement (Google Benchmark writes only `error_message` for one), so it
// cannot become a point — but it is a fact about the run, and hiding it would
// make a case look like it was simply never measured.
type Failed struct {
	Name    string
	Message string
}

// Report is one parsed benchmark report: the measurements of one run, stamped
// with the time the file itself recorded, plus what the run said about its
// context.
type Report struct {
	// Date is when the measurement was taken, taken from the file's context.
	// It is what the history plots on its x axis: it comes from the benchmark,
	// so reruns of one commit are distinguishable and the report stands on its
	// own without referring to the commit it was produced from. Zero when the
	// file carried no usable date (then the commit's arrival time is used).
	Date time.Time
	// Host is the `host_name` of the context, the machine the benchmark ran on
	// as the benchmark saw it. Informational: the site's own environment name
	// is what the charts group by.
	Host string
	// LibraryVersion and LibraryBuildType are the `library_version` /
	// `library_build_type` of the context, when present.
	LibraryVersion   string
	LibraryBuildType string
	Cases            []Case
	Failed           []Failed
}

// ParseReport reads one benchmark report. A file that is not a report is
// reported as ErrNotReport; anything else that goes wrong is a specific error
// naming the case or metric at fault, and the caller lists it on the page.
func ParseReport(data []byte) (*Report, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		// Not a JSON object: plain text, an array, a bare scalar. Nothing here
		// claims to be a report.
		return nil, ErrNotReport
	}
	rawBenchmarks, ok := doc["benchmarks"]
	if !ok {
		// Valid JSON, but not a report (a figure document, a config dump, a
		// JSON log). The `benchmarks` array is the format's marker: Google
		// Benchmark always writes one, and nothing else does.
		return nil, ErrNotReport
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(rawBenchmarks, &entries); err != nil {
		return nil, errors.New("benchmarks must be an array")
	}

	report := &Report{Cases: make([]Case, 0, len(entries))}
	if rawCtx, ok := doc["context"]; ok {
		parseContext(report, rawCtx)
	}
	if len(entries) > maxCases {
		return nil, fmt.Errorf("too many benchmarks: %d, at most %d", len(entries), maxCases)
	}

	// One file may carry the same case name more than once: Google Benchmark
	// writes one entry per repetition (`repetitions`), and a case reported
	// through several labels may repeat too. They are one case with several
	// measurements of it, so the metrics are collected per name and folded
	// later by the history — but a *within-file* duplicate of the same metric
	// would be two numbers for one (case, metric, file), which the aggregation
	// treats as independent samples. That is the right reading: the run
	// measured it twice.
	byName := make(map[string]int)
	for i, rawEntry := range entries {
		name, metrics, failure, err := parseBenchmark(i, rawEntry)
		if err != nil {
			return nil, err
		}
		if failure != nil {
			report.Failed = append(report.Failed, *failure)
			continue
		}
		if idx, seen := byName[name]; seen {
			report.Cases[idx].Metrics = mergeMetrics(report.Cases[idx].Metrics, metrics)
			continue
		}
		if len(report.Cases) >= maxCases {
			return nil, fmt.Errorf("too many cases: more than %d distinct names", maxCases)
		}
		byName[name] = len(report.Cases)
		report.Cases = append(report.Cases, Case{Name: name, Metrics: metrics})
	}
	return report, nil
}

// parseContext reads the file's context block: the date (the x axis), and the
// informational host and library fields.
func parseContext(report *Report, raw json.RawMessage) {
	var ctx struct {
		Date             string `json:"date"`
		HostName         string `json:"host_name"`
		LibraryVersion   string `json:"library_version"`
		LibraryBuildType string `json:"library_build_type"`
	}
	if err := json.Unmarshal(raw, &ctx); err != nil {
		return // a context of the wrong shape costs the labels, not the data
	}
	report.Host = strings.TrimSpace(ctx.HostName)
	report.LibraryVersion = strings.TrimSpace(ctx.LibraryVersion)
	report.LibraryBuildType = strings.TrimSpace(ctx.LibraryBuildType)
	if d := strings.TrimSpace(ctx.Date); d != "" {
		// RFC 3339 is what Google Benchmark writes; a file with a broken date
		// keeps the measurements and loses only the x axis, which the history
		// falls back to the commit's arrival time for.
		if parsed, err := time.Parse(time.RFC3339, d); err == nil {
			report.Date = parsed
		}
	}
}

// parseBenchmark reads one entry of the benchmarks array. It returns either the
// case name and its metrics, or the failure the entry reports — Google
// Benchmark writes `error_occurred` when a benchmark could not run.
func parseBenchmark(i int, raw json.RawMessage) (string, []Metric, *Failed, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", nil, nil, fmt.Errorf("benchmark %d is not an object", i)
	}

	name, err := stringField(fields, "name")
	if err != nil {
		// Fall back to run_name, which Google Benchmark always writes.
		name, err = stringField(fields, "run_name")
	}
	if err != nil {
		return "", nil, nil, fmt.Errorf("benchmark %d has no name (neither name nor run_name)", i)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil, nil, fmt.Errorf("benchmark %d: name must not be empty", i)
	}
	if len(name) > maxCaseNameLen {
		return "", nil, nil, fmt.Errorf("case %q: name is longer than %d characters", name, maxCaseNameLen)
	}

	// A failed benchmark has no numbers to plot; it is reported, not parsed.
	if failed, _ := fields["error_occurred"]; failed != nil {
		var isFailed bool
		if err := json.Unmarshal(failed, &isFailed); err == nil && isFailed {
			msg, _ := stringField(fields, "error_message")
			return name, nil, &Failed{Name: name, Message: strings.TrimSpace(msg)}, nil
		}
	}

	metrics, err := metricsOf(name, fields)
	if err != nil {
		return "", nil, nil, err
	}
	return name, metrics, nil, nil
}

// metricsOf turns one entry's numeric columns into metrics: the two time
// columns in their declared time_unit, and every other numeric extra field.
func metricsOf(name string, fields map[string]json.RawMessage) ([]Metric, error) {
	// The time unit is the unit of real_time and cpu_time; a file without one
	// is taken as seconds, Google Benchmark's default.
	timeUnit, _ := stringField(fields, "time_unit")
	timeUnit = strings.TrimSpace(timeUnit)
	if timeUnit == "" {
		timeUnit = "s"
	}

	out := make([]Metric, 0, len(fields))
	for metricName, raw := range fields {
		// The columns that describe the entry rather than measure it.
		if reservedBenchmarkField(metricName) {
			continue
		}
		value, ok, err := numberField(raw)
		if err != nil {
			return nil, fmt.Errorf("case %q: field %q: %v", name, metricName, err)
		}
		if !ok {
			continue // not a number: a label, a string statistic, a nested block
		}

		metric := Metric{Name: metricName, Value: value, Unit: "1", Better: BetterHigher}
		switch metricName {
		case "real_time":
			metric.Name, metric.Unit, metric.Better = MetricRealTime, timeUnit, BetterLower
		case "cpu_time":
			metric.Name, metric.Unit, metric.Better = MetricCPUTime, timeUnit, BetterLower
		}
		if len(metric.Name) > maxMetricNameLen {
			return nil, fmt.Errorf("case %q: metric name %q is longer than %d characters", name, metricName, maxMetricNameLen)
		}
		if len(metric.Unit) > maxUnitLen {
			return nil, fmt.Errorf("case %q: metric %q: unit is longer than %d characters", name, metric.Name, maxUnitLen)
		}
		if !isFinite(value) {
			return nil, fmt.Errorf("case %q: metric %q: value must be a finite number", name, metric.Name)
		}
		out = append(out, metric)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("case %q has no numeric measurement (neither real_time nor any other numeric field)", name)
	}
	if len(out) > maxMetrics {
		return nil, fmt.Errorf("case %q: too many metrics: %d, at most %d", name, len(out), maxMetrics)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// reservedBenchmarkField reports whether a column describes the benchmark run
// rather than measuring it: the identity and shape of the run. A numeric extra
// field is a measurement (a benchmark attaches its own counters that way); one
// of these is metadata, and plotting "iterations" as a performance metric would
// say nothing about the code.
func reservedBenchmarkField(name string) bool {
	switch name {
	case "name", "run_name", "family_index", "per_family_instance_index",
		"run_type", "repetitions", "repetition_index", "threads",
		"iterations", "label", "time_unit",
		"error_occurred", "error_message", "report_big_o", "big_o", "complexity",
		"skipped", "aggregate_name", "aggregate_unit":
		return true
	}
	return false
}

// mergeMetrics folds one entry's metrics into a case's existing ones, keeping
// the name set sorted and dropping a metric the case already has (the first
// measurement of a name wins; the history treats each entry as its own sample,
// so a repeat is not lost — it was already collected).
func mergeMetrics(into, from []Metric) []Metric {
	seen := make(map[string]bool, len(into))
	for _, m := range into {
		seen[m.Name] = true
	}
	for _, m := range from {
		if seen[m.Name] {
			continue
		}
		seen[m.Name] = true
		into = append(into, m)
	}
	sort.Slice(into, func(i, j int) bool { return into[i].Name < into[j].Name })
	return into
}

// stringField reads a string field, or "" when it is absent or not a string.
func stringField(fields map[string]json.RawMessage, name string) (string, error) {
	raw, ok := fields[name]
	if !ok {
		return "", fmt.Errorf("%s is missing", name)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s must be a string", name)
	}
	return s, nil
}

// numberField reads a field as a number. ok is false when the value is not a
// number at all (a label, a string statistic, a nested object), which the
// caller skips; err is set for a numeric value that is unusable (an infinity
// a too-large literal turned into).
func numberField(raw json.RawMessage) (value float64, ok bool, err error) {
	var probe any
	if err := json.Unmarshal(raw, &probe); err != nil {
		return 0, false, nil
	}
	f, isNumber := probe.(float64)
	if !isNumber {
		return 0, false, nil
	}
	if !isFinite(f) {
		return 0, false, errors.New("value must be a finite number")
	}
	return f, true, nil
}

// isFinite reports whether f is a real number. JSON cannot spell NaN or an
// infinity, but a value too large for a float64 can arrive as one (+Inf), and
// it would poison every median it entered.
func isFinite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}
