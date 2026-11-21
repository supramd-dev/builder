package performance

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The report format is Google Benchmark's JSON (`--benchmark_format=json`).
// These tests pin the translation: which columns become metrics, what unit and
// direction they get, what a failed benchmark does, and which fields are
// metadata rather than measurements.

const benchReport = `{
  "context": {
    "date": "2026-11-21T22:41:45+08:00",
    "host_name": "Mac-mini.local",
    "executable": "./cmake-build-default/benchmarks/cases/md-bench",
    "num_cpus": 10,
    "library_version": "1.0.0",
    "library_build_type": "release",
    "mpi_ranks": 1,
    "mpi_reduce": "max"
  },
  "benchmarks": [
    {
      "name": "BM_EamHash/0",
      "family_index": 0,
      "per_family_instance_index": 0,
      "run_name": "BM_EamHash/0",
      "run_type": "iteration",
      "repetitions": 1,
      "repetition_index": 0,
      "threads": 1,
      "label": "force",
      "iterations": 200,
      "real_time": 56.7361062499549,
      "cpu_time": 56.721363335,
      "time_unit": "ms",
      "atom_steps/s": 282007.368103671,
      "atoms": 16000,
      "ns/day": 1.52283978775982,
      "rank_time_max": 11.347221249991,
      "rank_time_min": 11.347221249991
    },
    {
      "name": "BM_Mtp/0",
      "family_index": 2,
      "per_family_instance_index": 0,
      "run_name": "BM_Mtp/0",
      "run_type": "iteration",
      "repetitions": 1,
      "repetition_index": 0,
      "threads": 1,
      "error_occurred": true,
      "error_message": "this build has no mlip-2 (MTP) potential"
    }
  ]
}`

func TestParseReportReadsGoogleBenchmarkJSON(t *testing.T) {
	r, err := ParseReport([]byte(benchReport))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	// The context supplies the x axis and the labels; a missing one costs
	// those, not the data.
	if r.Date.IsZero() || r.Date.Format(time.RFC3339) != "2026-11-21T22:41:45+08:00" {
		t.Fatalf("date = %v", r.Date)
	}
	if r.Host != "Mac-mini.local" || r.LibraryVersion != "1.0.0" || r.LibraryBuildType != "release" {
		t.Fatalf("context = %+v", r)
	}

	// The failed entry is reported, never measured.
	if len(r.Cases) != 1 || r.Cases[0].Name != "BM_EamHash/0" {
		t.Fatalf("cases = %+v", r.Cases)
	}
	if len(r.Failed) != 1 || r.Failed[0].Name != "BM_Mtp/0" ||
		!strings.Contains(r.Failed[0].Message, "mlip-2") {
		t.Fatalf("failed = %+v", r.Failed)
	}

	// The two time columns become metrics in their declared unit, lower is
	// better; every other numeric extra field is a metric of its own with no
	// unit to claim.
	byName := map[string]Metric{}
	for _, m := range r.Cases[0].Metrics {
		byName[m.Name] = m
	}
	real, ok := byName[MetricRealTime]
	if !ok || real.Unit != "ms" || real.Better != BetterLower || real.Value != 56.7361062499549 {
		t.Fatalf("real_time metric = %+v", real)
	}
	cpu, ok := byName[MetricCPUTime]
	if !ok || cpu.Unit != "ms" || cpu.Better != BetterLower {
		t.Fatalf("cpu_time metric = %+v", cpu)
	}
	steps, ok := byName["atom_steps/s"]
	if !ok || steps.Value != 282007.368103671 || steps.Unit != "1" {
		t.Fatalf("extra metric = %+v", steps)
	}
	if byName["ns/day"].Value != 1.52283978775982 {
		t.Fatalf("ns/day = %+v", byName["ns/day"])
	}

	// The metadata columns are not measurements: plotting "iterations" or
	// "threads" as a performance metric would say nothing about the code.
	for _, name := range []string{"iterations", "threads", "family_index", "repetitions", "label"} {
		if _, present := byName[name]; present {
			t.Errorf("%q should be metadata, not a metric", name)
		}
	}
	// Sorted by name, so two files listing them differently render the same.
	names := make([]string, 0, len(r.Cases[0].Metrics))
	for _, m := range r.Cases[0].Metrics {
		names = append(names, m.Name)
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] > names[i] {
			t.Fatalf("metrics are not sorted: %v", names)
		}
	}
}

func TestParseReportRepeatedEntriesOfOneCase(t *testing.T) {
	// Google Benchmark writes one entry per repetition; they are one case with
	// several measurements, not two cases.
	const repeated = `{"benchmarks": [
	  {"name": "BM_X/0", "real_time": 10, "cpu_time": 10, "time_unit": "ms"},
	  {"name": "BM_X/0", "real_time": 12, "cpu_time": 12, "time_unit": "ms"}
	]}`
	r, err := ParseReport([]byte(repeated))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(r.Cases) != 1 || r.Cases[0].Name != "BM_X/0" {
		t.Fatalf("cases = %+v", r.Cases)
	}
	// The name set is the union, and the first measurement of a name wins —
	// the history folds the repeated entry as its own sample at a higher level,
	// but the report itself has one metric per name.
	if len(r.Cases[0].Metrics) != 2 {
		t.Fatalf("metrics = %+v", r.Cases[0].Metrics)
	}
}

func TestParseReportDefaultsAndFallbacks(t *testing.T) {
	// No time_unit: Google Benchmark's default is seconds.
	r, err := ParseReport([]byte(`{"benchmarks":[{"name":"BM_A","real_time":1.5}]}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m := r.Cases[0].Metrics[0]; m.Unit != "s" || m.Name != MetricRealTime {
		t.Fatalf("default unit = %+v", m)
	}
	// No context: the date is zero (the history falls back to the commit's
	// arrival) and nothing fails.
	if !r.Date.IsZero() || r.Host != "" {
		t.Fatalf("report without a context = %+v", r)
	}
	// run_name stands in when name is missing.
	r, err = ParseReport([]byte(`{"benchmarks":[{"run_name":"BM_B","cpu_time":2}]}`))
	if err != nil || r.Cases[0].Name != "BM_B" {
		t.Fatalf("run_name fallback: %+v, %v", r, err)
	}
}

func TestParseReportRejectsMalformedReports(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"benchmarks not an array", `{"benchmarks": 3}`, "benchmarks must be an array"},
		{"entry not an object", `{"benchmarks": [3]}`, "is not an object"},
		{"no name", `{"benchmarks": [{"real_time": 1}]}`, "has no name"},
		{"empty name", `{"benchmarks": [{"name": "  ", "real_time": 1}]}`, "must not be empty"},
		{"name too long", `{"benchmarks": [{"name": "` + strings.Repeat("x", 200) + `", "real_time": 1}]}`, "longer than"},
		{"no numeric measurement", `{"benchmarks": [{"name": "BM_A", "label": "x"}]}`, "no numeric measurement"},
		{"too many cases", manyBenchmarks(501), "too many benchmarks"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseReport([]byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// manyBenchmarks builds a report with n distinct cases.
func manyBenchmarks(n int) string {
	var b strings.Builder
	b.WriteString(`{"benchmarks":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"name":"BM_`)
		b.WriteString(strings.Repeat("x", i%7+1))
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`","real_time":1}`)
	}
	b.WriteString(`]}`)
	return b.String()
}

func TestParseReportIgnoresFilesThatAreNotReports(t *testing.T) {
	for _, body := range []string{
		"plain log output",
		`{"schema": 1, "cases": []}`, // the old hand-written format: no longer read
		`{"data": [], "layout": {}}`,
		`[1,2,3]`,
		``,
	} {
		if _, err := ParseReport([]byte(body)); !errors.Is(err, ErrNotReport) {
			t.Errorf("%q: err = %v, want ErrNotReport", body, err)
		}
	}
}
