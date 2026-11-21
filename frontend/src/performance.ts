// The performance page's chart model.
//
// The server does the reading and the statistics (server/performance):
// GET /api/performance returns points that are already aggregated per (case,
// metric, environment, commit) — one point per commit, the median of that
// commit's repeated measurements. What is left is presentation: which metrics
// and cases the page offers, how a chart's traces are grouped, how a value and
// its unit read. That lives here rather than in the page so `node --test` can
// import it — node runs .ts, not .tsx — and so the page stays markup.

import type {
  PerformanceCase,
  PerformanceHistory,
  PerformanceMetric,
  PerformancePoint,
} from './api'

export type Better = 'higher' | 'lower'

// MetricOption is one entry of the metric selector: a metric any case
// measured, with the unit and direction its reports declared, and the cases
// that measured it. Several cases sharing a metric name share one entry — a
// selector that listed "throughput" once per case would be unusable.
export interface MetricOption {
  name: string
  unit: string
  better: Better
  cases: string[]
}

// ChartPoint is one measurement as a chart draws it.
export interface ChartPoint {
  // Epoch milliseconds. Plotly takes numbers on a date axis, and the number is
  // what its hover is formatted from.
  x: number
  value: number
  sha: string
  environment: string
  // How many measurements the point folds (retries of the same commit).
  samples: number
}

// Trace is one environment's measurements of one case's metric: one scattered
// series in the chart.
export interface Trace {
  environmentId: number
  environment: string
  points: ChartPoint[]
}

// metricOptions returns the selector's choices: every metric any case
// measured, sorted by name, each listing its cases in the history's order
// (which the server already sorts by name).
export function metricOptions(history: PerformanceHistory): MetricOption[] {
  const byName = new Map<string, MetricOption>()
  for (const c of history.cases) {
    for (const m of c.metrics) {
      const option = byName.get(m.name)
      if (option) {
        if (!option.cases.includes(c.name)) option.cases.push(c.name)
        continue
      }
      byName.set(m.name, { name: m.name, unit: m.unit, better: m.better, cases: [c.name] })
    }
  }
  return [...byName.values()].sort((a, b) => a.name.localeCompare(b.name))
}

// casesWithMetric returns the cases that measured metric, in history order.
// The page draws one chart per case — different cases are different
// experiments, and putting two curves on one axis would compare them by
// accident.
export function casesWithMetric(history: PerformanceHistory, metric: string): PerformanceCase[] {
  return history.cases.filter((c) => c.metrics.some((m) => m.name === metric))
}

// metricOf returns what a case's report said about one of its metrics, or
// undefined when the case never measured it.
export function metricOf(
  history: PerformanceHistory,
  caseName: string,
  metric: string,
): PerformanceMetric | undefined {
  const c = history.cases.find((item) => item.name === caseName)
  return c?.metrics.find((m) => m.name === metric)
}

// tracesFor groups one case's metric into traces, one per environment, each
// ordered by measurement time. environmentId 0 (or omitted) keeps every
// environment; any other value keeps only that one — the selector's "all
// machines" and "this machine" cases.
export function tracesFor(
  points: PerformancePoint[],
  caseName: string,
  metric: string,
  environmentId = 0,
): Trace[] {
  const byEnv = new Map<number, Trace>()
  for (const p of points) {
    if (p.case !== caseName || p.metric !== metric) continue
    if (environmentId !== 0 && p.environmentId !== environmentId) continue
    const at = Date.parse(p.at)
    if (!Number.isFinite(at)) continue

    let trace = byEnv.get(p.environmentId)
    if (!trace) {
      trace = { environmentId: p.environmentId, environment: p.environment, points: [] }
      byEnv.set(p.environmentId, trace)
    }
    trace.points.push({
      x: at,
      value: p.value,
      sha: p.sha,
      environment: p.environment,
      samples: p.samples,
    })
  }

  const traces = [...byEnv.values()]
  // A scatter's x order is what a reader follows, so it is set here rather
  // than trusted from the response; the server sorts points for the same
  // reason (case, metric, environment, time) but a chart must not depend on it.
  for (const trace of traces) {
    trace.points.sort((a, b) => a.x - b.x)
  }
  traces.sort((a, b) => a.environment.localeCompare(b.environment))
  return traces
}

// axisTitle labels a chart's y axis: the metric, the unit it is measured in,
// and which direction is the good one — "throughput (step/s) · higher is
// better". The unit is what the report declared; "1" is SI for a plain count
// and is not written out.
export function axisTitle(metric: string, unit: string, better: Better): string {
  const unitLabel = unit === '1' || unit === '' ? metric : `${metric} (${unit})`
  return `${unitLabel} · ${better === 'lower' ? 'lower is better' : 'higher is better'}`
}

// formatValue renders one measurement for a hover or a table cell: grouped
// thousands, and no more decimals than the magnitude is worth.
//   formatValue(1523.4, 'step/s') -> "1,523 step/s"
//   formatValue(12.44, 's')       -> "12.44 s"
//   formatValue(0.877, '%')       -> "0.88%"
export function formatValue(value: number, unit: string): string {
  const text = formatNumber(value)
  if (unit === '' || unit === '1') return text
  if (unit === '%') return `${text}%`
  return `${text} ${unit}`
}

// formatNumber rounds to a few significant decimals: whole numbers for
// anything in the hundreds and up, one for the tens, two below.
function formatNumber(value: number): string {
  const abs = Math.abs(value)
  const digits = abs >= 100 ? 0 : abs >= 10 ? 1 : 2
  return value.toLocaleString('en-US', {
    minimumFractionDigits: 0,
    maximumFractionDigits: digits,
  })
}

// shortSHA is the seven-character commit spelling a hover shows; the full sha
// is long enough to push everything else off the tooltip.
export function shortSHA(sha: string): string {
  return sha.length > 7 ? sha.slice(0, 7) : sha
}

// --- reading a benchmark report (the run detail page) ---

// ReportMetric is one measurement of one case, translated from Google
// Benchmark's JSON the way server/performance translates it: the value, the
// unit the column carries, and which direction is good.
export interface ReportMetric {
  name: string
  value: number
  unit: string
  better: Better
}

// ReportCase is one case of one report file.
export interface ReportCase {
  name: string
  metrics: ReportMetric[]
}

// ReportFailed is a benchmark the binary reported as an error: it measured
// nothing, but it is a fact about the run and is shown rather than hidden.
export interface ReportFailed {
  name: string
  message: string
}

// Report is one parsed benchmark report: what one performance run measured.
export interface Report {
  // date is the file's context.date (empty when it carried none), the chart's
  // x axis.
  date: string
  // host / libraryVersion are the context's labels, shown next to the table.
  host: string
  libraryVersion: string
  cases: ReportCase[]
  failed: ReportFailed[]
}

// ParseReportResult is the outcome of reading one file. report is null when
// the file is not a report at all (a log, a *.plotly.json figure) — those are
// skipped in silence, exactly as the server does; error is set when the file
// claims to be a report (it has a `benchmarks` array) and is malformed, which
// the page shows.
export interface ParseReportResult {
  report: Report | null
  error: string
}

// Google Benchmark's own metric names, mirroring server/performance's
// MetricRealTime / MetricCPUTime. The file's time_unit is the unit.
export const METRIC_REAL_TIME = 'time/real'
export const METRIC_CPU_TIME = 'time/cpu'

// reservedBenchmarkField reports whether a column describes the benchmark run
// rather than measuring it — the same list the server keeps. A numeric extra
// field is a measurement; one of these is metadata, and plotting "iterations"
// as a performance metric would say nothing about the code.
const RESERVED_BENCHMARK_FIELDS = new Set([
  'name',
  'run_name',
  'family_index',
  'per_family_instance_index',
  'run_type',
  'repetitions',
  'repetition_index',
  'threads',
  'iterations',
  'label',
  'time_unit',
  'error_occurred',
  'error_message',
  'report_big_o',
  'big_o',
  'complexity',
  'skipped',
  'aggregate_name',
  'aggregate_unit',
])

// parsePerformanceReport reads one artifact's text as a Google Benchmark JSON
// report — the file `--benchmark_format=json` writes.
//
// It mirrors server/performance's ParseReport, so a file the server charts
// renders here and a file the server calls broken reads as broken: the marker
// is a `benchmarks` array, `real_time`/`cpu_time` become `time/real` and
// `time/cpu` in the file's `time_unit` (lower is better), every other numeric
// column becomes a metric of its own, and an entry with `error_occurred` is a
// failure rather than a measurement. A JSON document without `benchmarks` is
// not a report and returns { report: null } with no error.
export function parsePerformanceReport(text: string): ParseReportResult {
  let doc: unknown
  try {
    doc = JSON.parse(text)
  } catch {
    return { report: null, error: '' } // not JSON: a log, not a report
  }
  if (typeof doc !== 'object' || doc === null || Array.isArray(doc)) {
    return { report: null, error: '' }
  }
  const obj = doc as Record<string, unknown>
  if (!Array.isArray(obj.benchmarks)) {
    return { report: null, error: '' } // valid JSON, but not a benchmark report
  }

  const report: Report = { date: '', host: '', libraryVersion: '', cases: [], failed: [] }
  if (typeof obj.context === 'object' && obj.context !== null) {
    const ctx = obj.context as Record<string, unknown>
    if (typeof ctx.date === 'string') report.date = ctx.date.trim()
    if (typeof ctx.host_name === 'string') report.host = ctx.host_name.trim()
    if (typeof ctx.library_version === 'string') report.libraryVersion = ctx.library_version.trim()
  }

  // One file may carry a case name more than once (one entry per repetition):
  // they are one case, and the first measurement of a name wins, exactly as the
  // server folds them.
  const byName = new Map<string, ReportCase>()
  for (const [i, rawEntry] of (obj.benchmarks as unknown[]).entries()) {
    if (typeof rawEntry !== 'object' || rawEntry === null || Array.isArray(rawEntry)) {
      return { report: null, error: `benchmark ${i} is not an object` }
    }
    const entry = rawEntry as Record<string, unknown>
    const name = stringOf(entry.name) || stringOf(entry.run_name)
    if (name === '') return { report: null, error: `benchmark ${i} has no name (neither name nor run_name)` }

    if (entry.error_occurred === true) {
      report.failed.push({ name, message: stringOf(entry.error_message) })
      continue
    }

    const metrics = metricsOf(name, entry)
    if ('error' in metrics) return { report: null, error: metrics.error }
    const existing = byName.get(name)
    if (existing) {
      for (const m of metrics) {
        if (!existing.metrics.some((x) => x.name === m.name)) existing.metrics.push(m)
      }
      existing.metrics.sort((a, b) => a.name.localeCompare(b.name))
      continue
    }
    metrics.sort((a, b) => a.name.localeCompare(b.name))
    const c: ReportCase = { name, metrics }
    byName.set(name, c)
    report.cases.push(c)
  }
  return { report, error: '' }
}

// metricsOf turns one entry's numeric columns into metrics: the two time
// columns in their declared unit, and every other numeric extra field as a
// plain count.
function metricsOf(name: string, entry: Record<string, unknown>): ReportMetric[] | { error: string } {
  const timeUnit = stringOf(entry.time_unit) || 's'
  const out: ReportMetric[] = []
  for (const [field, raw] of Object.entries(entry)) {
    if (RESERVED_BENCHMARK_FIELDS.has(field)) continue
    if (typeof raw !== 'number' || !Number.isFinite(raw)) continue
    const metric = { name: field, value: raw, unit: '1', better: 'higher' as Better }
    if (field === 'real_time') {
      metric.name = METRIC_REAL_TIME
      metric.unit = timeUnit
      metric.better = 'lower'
    } else if (field === 'cpu_time') {
      metric.name = METRIC_CPU_TIME
      metric.unit = timeUnit
      metric.better = 'lower'
    }
    out.push(metric)
  }
  if (out.length === 0) {
    return { error: `case ${JSON.stringify(name)} has no numeric measurement` }
  }
  return out
}

// stringOf reads a string field, or '' when it is absent or not a string.
function stringOf(v: unknown): string {
  return typeof v === 'string' ? v.trim() : ''
}

// --- reading a generated analysis file (uploaded back into the charts) ---

// SummarySchema is the analysis file format's version, mirroring the server's.
export const SUMMARY_SCHEMA = 1

// SummaryFile is a generated analysis, as JSON. It is the same shape the
// server writes (server/performance/summary.go); the page only needs the parts
// it charts, so the rest stays untyped.
interface SummaryFile {
  schema?: unknown
  generatedAt?: unknown
  window?: { days?: unknown; environment?: unknown }
  cases?: unknown
  truncated?: unknown
}

// parsePerformanceSummary validates an uploaded analysis file and returns the
// History shape the charts already draw from — so an uploaded file needs no
// second rendering path. It throws with a readable message when the file is
// not one (which the page shows as an error, unlike a report: the operator
// picked this file).
export function parsePerformanceSummary(text: string): PerformanceHistory {
  let doc: SummaryFile
  try {
    doc = JSON.parse(text) as SummaryFile
  } catch {
    throw new Error('the file is not JSON')
  }
  if (typeof doc !== 'object' || doc === null) throw new Error('the file is not a performance summary')
  if (doc.schema !== SUMMARY_SCHEMA) {
    throw new Error(
      `summary schema ${String(doc.schema)} is not supported (this page reads ${SUMMARY_SCHEMA})`,
    )
  }
  if (!Array.isArray(doc.cases)) throw new Error('the summary has no cases array')

  const points: PerformanceHistory['points'] = []
  const cases: PerformanceHistory['cases'] = []
  for (const rawCase of doc.cases as unknown[]) {
    const c = rawCase as Record<string, unknown>
    const caseName = typeof c.name === 'string' ? c.name : ''
    if (caseName === '') throw new Error('a case in the summary has no name')
    const metrics: PerformanceHistory['cases'][number]['metrics'] = []
    for (const rawMetric of (Array.isArray(c.metrics) ? c.metrics : []) as unknown[]) {
      const m = rawMetric as Record<string, unknown>
      const metricName = typeof m.name === 'string' ? m.name : ''
      const unit = typeof m.unit === 'string' ? m.unit : ''
      if (metricName === '') throw new Error(`case ${JSON.stringify(caseName)} has a metric with no name`)
      if (unit === '') throw new Error(`case ${JSON.stringify(caseName)}: metric ${JSON.stringify(metricName)} has no unit`)
      const better: Better = m.better === 'lower' ? 'lower' : 'higher'
      metrics.push({ name: metricName, unit, better })
      for (const rawEnv of (Array.isArray(m.environments) ? m.environments : []) as unknown[]) {
        const e = rawEnv as Record<string, unknown>
        const envId = typeof e.environmentId === 'number' ? e.environmentId : 0
        const envName = typeof e.environment === 'string' ? e.environment : ''
        for (const rawPoint of (Array.isArray(e.points) ? e.points : []) as unknown[]) {
          const p = rawPoint as Record<string, unknown>
          if (typeof p.at !== 'string' || typeof p.value !== 'number') {
            throw new Error(
              `case ${JSON.stringify(caseName)}: metric ${JSON.stringify(metricName)} has a point without a time or a value`,
            )
          }
          points.push({
            case: caseName,
            metric: metricName,
            unit,
            better,
            environmentId: envId,
            environment: envName,
            at: p.at,
            commitId: typeof p.commitId === 'number' ? p.commitId : 0,
            sha: typeof p.sha === 'string' ? p.sha : '',
            samples: typeof p.samples === 'number' ? p.samples : 1,
            value: p.value,
          })
        }
      }
    }
    if (metrics.length === 0) throw new Error(`case ${JSON.stringify(caseName)} has no metrics`)
    cases.push({ name: caseName, metrics })
  }

  const envs = new Map<number, string>()
  for (const p of points) envs.set(p.environmentId, p.environment)
  return {
    since: '',
    generatedAt: typeof doc.generatedAt === 'string' ? doc.generatedAt : '',
    truncated: doc.truncated === true,
    environments: [...envs.entries()]
      .map(([id, name]) => ({ id, name }))
      .sort((a, b) => a.name.localeCompare(b.name)),
    cases,
    points,
    ignored: [],
  }
}
