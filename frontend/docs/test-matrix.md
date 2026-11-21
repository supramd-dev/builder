# The test matrix (md-builder.yaml)

Place a md-builder.yaml at the **root of the code repository** — it
changes with the code, and a push that changes it changes the dispatch.
On every push the server reads it at the pushed commit (git show
<sha>:md-builder.yaml), so matrix changes take effect on the commit
that introduces them.

A fully commented, copy-paste starting point lives in the md-builder
source tree as
[md-builder.example.yaml](https://github.com/genshen/md-builder/blob/main/md-builder.example.yaml).

## Full example

```yaml
version: 3

# Optional defaults, merged into every matrix entry (maps merge key-wise,
# scalars are overridden per entry).
defaults:
  timeout: 3600                 # per-command timeout seconds (hard cap 4h);
                                # a command that outlives it is reported
                                # with the "timeout" status
  env:
    OMP_NUM_THREADS: "4"
  variables:                    # templates, expanded on the environment
    BUILD_ROOT: "$MD_CODE_DIR/build"
  build:
    # A plain shell command — cmake/make/script, whatever the project uses.
    command: "cmake -DCMAKE_BUILD_TYPE=Release . && cmake --build . -j8"

# Regression presets: shared test cases referenced by matrix entries.
# Each preset is one regression case — how to run it and which artifact
# files to collect.
presets:
  heat:
    description: Heat equation convergence
    command: "python3 run_heat.py"
    workdir: "regression/heat"        # relative to the code directory
    timeout: 1800
    artifacts: "out.xml"
  poisson:
    command: "python3 run_poisson.py --nt 200"
    artifacts: ["poisson.xml", "poisson.log"]

# Required: the matrix. Each entry names the tags an environment must
# carry; dispatch picks one matching enabled environment per entry.
matrix:
  - tags: [cpu]
    description: Generic CPU build
    env:
      CC: gcc
      CXX: g++
    variables:                    # merged over defaults.variables
      CMAKE_FLAGS: "-DENABLE_MPI=OFF"
    build:
      command: 'cmake -B "$BUILD_ROOT" $CMAKE_FLAGS . && cmake --build "$BUILD_ROOT"'
      description: "Build the code with gcc and cmake"
    unit:
      command: "ctest --test-dir build -L unit --output-on-failure"
      description: "Run unit tests"
      timeout: 600
      artifacts: "build/test_detail.xml"  # googletest XML file
    performance:
      # A benchmark, shaped exactly like unit — but its artifact files are
      # measurements, not verdicts, and it may be held to the night.
      command: "python3 bench.py --json bench.json"
      artifacts: "bench.json"
      window: "22:00-06:00"         # start only inside this interval
    regression:
      description: "Run regression tests"   # label of the stage as a whole
      use: [heat, poisson]          # which presets run here (empty = all)
  - tags: [gpu, cuda]
    env:
      CC: clang
    build:
      command: "./build.sh --cuda"   # any build tool, not just cmake
    unit:
      command: "ctest --test-dir build -L unit"
    regression:
      disable: [heat]           # run every preset except heat
```

## Field reference

| Field                        | Required | Description                                                        |
|------------------------------|----------|--------------------------------------------------------------------|
| version                      | yes      | Must be 3.                                                          |
| defaults                     | no       | Entry-level defaults: timeout, env, variables, build, unit, regression. |
| presets                      | no       | Shared regression cases (see below).                               |
| matrix                       | yes      | One or more entries; each entry needs tags and at least one stage.  |
| matrix[].tags                | yes      | Tags selecting the environment (see [Test environments](#/docs/environments)). Must be unique per entry. |
| matrix[].description         | no       | Human-readable label.                                               |
| matrix[].timeout             | no       | Default stage timeout in seconds (default 3600, capped at 14400).   |
| matrix[].env                 | no       | Extra environment variables exported for all stages — literal values. |
| matrix[].variables           | no       | Extra variables for this entry's stages, merged over defaults.variables — template values (see [Variables](#variables)). |
| matrix[].build               | no       | Build stage (see below).                                            |
| matrix[].unit                | no       | Unit test stage: at least command; optional description, workdir, timeout, artifacts, window, only. |
| matrix[].performance         | no       | Performance test stage: at least command; optional description, workdir, timeout, artifacts, window, only. |
| matrix[].regression          | no       | Regression selection: use and/or disable referencing presets; optional description and only (the stage's filter) for the stage as a whole. |
| unit.command                 | yes (per stage) | Shell command, or a list of commands (see Command lists).    |
| unit.description             | no       | Human-readable label of the stage, shown on its run detail page and stored with every triggered run. |
| unit.workdir                 | no       | Directory the command runs in (see Working directories).            |
| unit.artifacts               | no       | Artifact file path (or list) the runner fetches back (see Artifact files). |
| unit.timeout                 | no       | Stage timeout overriding defaults.                                  |
| performance.command          | yes (per stage) | Shell command(s) running the benchmark, same forms as unit.command. |
| performance.description      | no       | Human-readable label of the stage, shown on its run detail page.    |
| performance.workdir          | no       | Directory the command runs in (see Working directories).            |
| performance.artifacts        | no       | Measurement file path (or list) fetched back and stored as **series artifacts**; the Performance page plots the ones carrying a report `schema`, and none of them affects pass/fail (see Performance artifacts). |
| performance.timeout          | no       | Stage timeout overriding defaults — a benchmark is often the longest stage of an entry. |
| build.window / unit.window / performance.window / regression.window | no | Daily interval this stage may **start** in, e.g. `"22:00-06:00"` (see [Scheduling windows](#scheduling-windows)). |
| presets.\<name\>.window    | no       | Same, for one regression case; an entry-level regression.window is the default for the cases it selects. |
| build.only / unit.only / performance.only / regression.only | no | Which events and branches the stage runs for, e.g. `only: {push: {branches: [master, develop]}}` (see [Stage filters](#stage-filters)). Absent = every dispatch. |
| regression.description       | no       | Human-readable label of the regression stage as a whole (the container node); each case carries its preset's own description. |

The build stage is one shell command — or a list of them, like the
test stages (no built-in cmake support — write the
cmake/make/ninja/script invocation yourself):

| Field          | Description                                                          |
|----------------|----------------------------------------------------------------------|
| build.command  | Shell command compiling the code (required — entry or defaults), or a list of commands (see Command lists). |
| build.description | Human-readable label of the build stage, shown on its run detail page and stored with every triggered run (falls back to defaults.build.description). |
| build.workdir  | Directory the command runs in (same semantics as unit/presets).      |
| build.artifacts | Optional file path (or list) the runner fetches back after the build and stores on the build run — downloadable from the run's detail page. Never parsed: the build verdict is its exit code alone. |

Example — out-of-source cmake via the workdir and the built-in
`$MD_CODE_DIR` variable:

```yaml
build:
  command: 'cmake "$MD_CODE_DIR" -DCMAKE_BUILD_TYPE=Release && cmake --build . -j16'
  workdir: "build"   # runs in <code>/build
```

Every stage command runs under the remote `timeout` command, bounded by
the stage's timeout (default 3600s, capped at 4h); the stage's own SSH
session gets that timeout plus 5 minutes of slack.

A stage whose command outlives its timeout is a **`timeout`**, not a plain
`failed` — the outcome is the same, but the cause is what the pages show:

- the dashboard cell and the run page read "⏱ timeout" in their own color;
- the run's error and summary name the timeout and the command
  (`timed out after 30m0s: make -j8`, plus the log tail);
- the log gets a `task timed out: timed out after 30m0s: make -j8` line at
  the point the command was killed (its own output stays above it);
- the stages behind it are **skipped** with "upstream task build timed out"
  as the reason, exactly as a failure would leave them.

The remote `timeout` wrapper reports exit 124 when it fires, which is how
the runner tells a timeout from a command that exited 124 on its own
(nothing does, in practice). A command that ignores SIGTERM and outlives
the session's slack as well is cut by the session instead — same status,
same wording.

## Regression presets

Regression tests are defined **once**, in the top-level `presets` map,
and referenced from each matrix entry — the same case does not need to
be repeated per platform:

```yaml
presets:
  heat:
    description: Heat equation convergence
    command: "python3 run_heat.py"
    workdir: "regression/heat"
    timeout: 1800
    artifacts: "out.xml"
```

| Field                | Required | Description                                                   |
|----------------------|----------|---------------------------------------------------------------|
| presets.<name>.command | yes    | Shell command, or a list of commands (see Command lists).    |
| presets.<name>.description | no | Human-readable label of the case, shown on the case's own task page (and its runs); stored with every triggered run. |
| presets.<name>.workdir | no    | Directory the command runs in (see Working directories).     |
| presets.<name>.timeout | no     | Case timeout (falls back to defaults/matrix timeout).        |
| presets.<name>.artifacts | no    | Artifact files to collect (see Artifact files).              |

Each referenced preset becomes its **own task** in the graph
(“regression: heat”), nested under the stage's virtual container. It runs
after the build with its own timeout, its own log, its own attempt history
and its own run — which is what lets it be reported on, downloaded and
re-run on its own. The cases run independently — one failing case does not
stop the others — and the matrix cell is the container's rollup over all
cases of the entry.

A matrix entry selects presets with `regression.use` and
`regression.disable`:

- **use**: the list of preset names to run. When omitted or empty,
  **every preset runs** (in name order).
- **disable**: preset names removed from the used set — handy with an
  empty use (“everything except poisson”).
- Names in `use` or `disable` that do not exist in `presets` fail
  validation.

### Pass / fail of a case

A case's verdict is its **command's exit status** — nothing else:

- **exit 0 → passed**; any non-zero exit → failed. A timeout is the one
  non-zero exit with a status of its own — **`timeout`**, recorded by the
  runner rather than derived from the exit code (see the timeout paragraph
  under [Field reference](#/docs/test-matrix)) — while a failed `cd` into
  the workdir is a plain failure.
- An SSH-level failure (host unreachable, session dropped) fails the
  case the same way, with the transport error as the case's note.
- The preset's `artifacts` files **never flip the verdict** — they are
  stored as artifacts of the case's own run (per-case detail parsed
  in the browser). This differs from the unit stage, where artifact files
  reporting failed cases also fail the run.
- The case's own run counts as the **one** test the case is: `1/1 passed`
  when the command exits 0, `0/1 failed` otherwise. That count is the
  verdict, not a tally parsed out of the artifact files (the browser
  parses those for the per-case detail).
- An `MD-BUILDER-SUMMARY:` line only becomes the case's note; it cannot
  turn a non-zero exit into a pass.

The matrix cell is the **container's** state, which is the rollup of the
cases under it: any failed case fails the stage and the cell says which
ones ("3/4 cases passed; failed: heat"), all of them passed and the stage
passes, and while they are still being claimed it reads "2/4 cases passed;
2 queued". A container whose failures are all timeouts reads `timeout`
instead, and names them ("1/4 cases passed; timed out: poisson"); a mix of
both reads `failed` and names both causes. Cases run independently — one
failing case does not stop the others. When the clone or build ends
without passing — it failed, it timed out, or it was itself reported
`skipped` — every case is marked **skipped** with the upstream error as
its summary (and one log line of its own); if every case was skipped, the
stage itself reads `skipped`, not `passed`.

## Command lists

The `command` of the build stage, a unit stage or a regression preset
may be **one command or a list**:

```yaml
command: "make data && ctest -L unit"       # scalar: one bash -c line
command: ["make data", "ctest -L unit"]     # list: two commands
command: |                                  # block scalar: still one command
  ./configure --enable-mpi
  make -j8
```

- The **scalar** form is a single `bash -c` invocation — chain with `&&`,
  `;`, pipes or a block scalar however you like.
- The **list** form runs the entries in order, each under its own
  `timeout` wrapper, chained with `&&`: **a failing command stops the
  stage right there** — the remaining commands do not run, and the case
  fails with that command's exit code.
- Blank entries are dropped (handy with block scalars split into lines).

The list form is exactly equivalent to joining with `&&` in one string;
it just reads better (and keeps `&&` out of quoted yaml).

## Built-in environment variables

Every stage script (build, unit, regression case) exports these before
the stage command runs — the commands can rely on them:

| Variable       | Meaning                                                        |
|----------------|----------------------------------------------------------------|
| MD_COMMIT      | Full commit SHA under test.                                     |
| MD_ENV_NAME    | Name of the environment the stage runs on.                      |
| MD_ENV_TAGS    | Comma-separated tags of that environment.                       |
| MD_TASK_DIR    | Remote task directory (~/.md-builder/tasks/<sha12>).            |
| MD_CODE_DIR    | Code directory — MD_TASK_DIR/code.                              |
| MD_CASE        | Case name (regression case scripts only).                       |
| MD_SECRET_TOKEN | The site's secret token (Settings → Repository), when one is configured — see below. |

The yaml `env` variables are exported right after the MD_* variables,
so a command can override neither (they are exported earlier — see the
env setup script below for the override point).

```yaml
unit:
  command: "$MD_CODE_DIR/build/unit_tests --gtest_output=xml:$MD_CODE_DIR/build/test_detail.xml"
```

These references expand because the command itself runs inside the
stage script, on the environment, where `MD_*` is exported. A value in
`env`, by contrast, is a literal that is never expanded — see
[Variables](#variables) for the expanding alternative.

### Secret token (MD_SECRET_TOKEN)

Commands frequently need credentials — a private package mirror, an
artifact store, a licensed-software license server — that must not be
committed to the code repository. The site's **secret token**
(Settings → Repository → *Secret token for commands*) covers this: when
configured, it is exported to every stage script (build, unit,
regression cases — the same stages as the other MD_* variables) as
`MD_SECRET_TOKEN`:

```yaml
build:
  command: "cmake -DFETCH_TOKEN=\"$MD_SECRET_TOKEN\" . && cmake --build . -j8"
```

```yaml
presets:
  eos-table:
    command: "curl -sS -H \"Authorization: Bearer $MD_SECRET_TOKEN\" -o eos.tbl https://data.internal/eos.tbl && ./check_eos eos.tbl"
```

The token is write-only like the repository access token: the settings
form shows whether one is set, never the value. If a command echoes it
(`env`, `set -x`, `curl -v`), the runner replaces every occurrence with
`REDACTED` in the task log before storing it. When no token is
configured the variable is simply unset.

## Variables

`defaults` and each matrix entry may declare **`variables`**: named
values that the entry's stage commands use like any shell variable.
They are the *expanding* counterpart of `env`, and the difference
matters:

- an **`env`** value is a literal. `BUILD_ROOT: "$MD_CODE_DIR/build"`
  under `env` exports that text, single-quoted; nothing expands it, so a
  command reading `$BUILD_ROOT` gets a path with a `$` inside it.
- a **`variables`** value is a template, expanded by the stage script
  **on the environment**, when the stage runs.

Three kinds of reference are substituted there:

1. the built-in `MD_*` variables (`$MD_CODE_DIR`, `$MD_COMMIT`, …);
2. the entry's **other variables** — exported in dependency order, so
   one may be written in terms of another;
3. the **host** environment variables **that environment** allows
   (*Runner Envs* → the row's **Edit** form — `HOME`, `USER`, `LOGNAME`,
   `PATH`, `SHELL`, `TMPDIR` until its owner changes the list). Each host
   publishes its own names, so the same yaml can expand on one machine and
   stay literal on another. A name the entry's own `env` block exports
   counts too while it is on that list: `env` is exported before the
   variables.

Everything else stays literal: a typo like `$MD_CODEDIR` reaches the
command as the text `$MD_CODEDIR`, and the stage logs

```
warning: variables.<name>: $MD_CODEDIR is not a built-in variable, a variables entry or an allowed environment variable; kept literally
```

so a path never silently loses its `$`.

```yaml
defaults:
  variables:
    BUILD_ROOT: "$MD_CODE_DIR/build"

matrix:
  - tags: [cpu]
    variables:
      CMAKE_FLAGS: "-DCMAKE_BUILD_TYPE=Release -DENABLE_MPI=OFF"
      UNIT_XML: "$BUILD_ROOT/tests/unit.xml"   # BUILD_ROOT expands first
    build:
      command: 'cmake -B "$BUILD_ROOT" $CMAKE_FLAGS . && cmake --build "$BUILD_ROOT" -j8'
    unit:
      command: "./build/unit_tests --gtest_output=xml:$UNIT_XML"
```

An entry inherits `defaults.variables` key-wise and wins on conflicts,
exactly like `env`.

### Values are data, never code

A value is rendered as **one shell word**: expandable references become
double-quoted `${NAME}`, everything around them is single-quoted. A
value containing `$(…)`, backticks, quotes or a newline is therefore
text: `INJECT: "$(touch /tmp/x)"` exports that string, and a command
echoing `$INJECT` prints it instead of running it. The yaml cannot
splice shell syntax into a stage script through `variables`.

A literal `$` in a value is written `$$` (`PRICE: "5$$ per run"`); a
`$` that is not followed by a name (`50$`, `${ }`) is left alone.

### Order of the preamble exports

Every stage script builds its environment in this order:

1. the built-in `MD_*` variables;
2. the entry's `env` (literals, single-quoted);
3. the **environment setup script** (sourced — see below);
4. the entry's `variables` (templates, expanded here);
5. the `cd` into the working directory.

Because variables are expanded after the environment setup script, a
variable may build on what that script exports (module loads, host
paths pushed by `module load`, …) — and a variable of the same name
wins over the script's export. The `cd` comes last, so `workdir` may
reference a variable too.

### Allowing host variables

Which host environment variables a repository's yaml may read is the
**host owner's** decision, not the repository's: the list lives on the
environment itself — *Runner Envs* → the row's **Edit** form,
**Expandable host variables** — so two machines of the same site may
expose different names (see
[Test environments](#/docs/environments)). A new environment starts on a
minimal default list (`HOME, USER, PATH, …`). A name that is not on the
list stays literal, exactly like a typo; an owner may also clear the list
to allow none at all.

### Validation

Variables are checked when the yaml is read, so a broken entry fails
the dispatch with the offending name (a `dispatchError` on the commit
row) instead of shipping a script whose values depend on the export
order:

- the name must be a shell identifier (`[A-Za-z_][A-Za-z0-9_]*`);
- it may not start with `MD_` — reserved for the built-in variables,
  which always expand;
- it may not also appear in the entry's `env` — the name would have two
  values with different semantics, so keep it in one of the two;
- two variables may not reference each other in a cycle.

## Environment setup script

Each **environment** (configured on the site, not in the yaml) may
carry an env setup script — the script content is edited in the
environment settings form and stored on the server. On dispatch it is
written to the task dir as `md-builder-env-<hash>.sh` and **sourced by
every stage script** before the stage command (module loads, compiler
exports, virtualenv activation, …):

- **present**: every stage script runs `. md-builder-env-<hash>.sh`
  first; anything the script exports is visible to the build, unit and
  regression commands. It runs after the built-in `MD_*` and yaml `env`
  exports and before the yaml `variables`, so it can override the
  former, while a variable of the same name wins over it (see
  [Order of the preamble exports](#order-of-the-preamble-exports)).
- **absent**: the stage scripts log a warning and run without it.

See [Test environments](#/docs/environments).

## Working directories

`build.workdir`, `unit.workdir` and `presets.<name>.workdir` set the
directory a stage command runs in:

- **empty** (default): the code directory (MD_CODE_DIR).
- **relative**: MD_CODE_DIR/<workdir> — the directory must exist in the
  repository (the runner does not create it).
- **absolute**: used as-is on the remote host.

An out-of-source build is just a `workdir` plus a command that
configures against `"$MD_CODE_DIR"` (see the build example above).

## Scheduling windows

A stage may declare **when it is allowed to start**:

```yaml
build:       { command: "make -j8", window: "20:00-20:30" }
unit:        { command: "ctest -L unit" }              # any time
performance: { command: "./bench", window: "22:00-06:00" }
regression:
  window: "23:00-05:00"                                # default for its cases
  use: [heat, poisson]
presets:
  poisson: { command: "./poisson", window: "01:00-03:00" }  # a case's own wins
```

The feature exists for the load-sensitive benchmark: a performance run on
a shared cluster measures the code only if nothing else is running, so it
belongs at night while the same commit's unit tests can go now.

What a window does — and what it does not:

- It restricts **starting**, nothing else. Outside the interval the node
  stays **pending**: not failed, not skipped, not late. The scheduler
  simply does not claim it, so no worker is held either.
- **A running stage is never interrupted.** `"22:00-06:00"` means "starts
  between 22:00 and 06:00", not "runs only then" — a benchmark that
  overruns into the morning finishes.
- Dependents wait naturally: a stage claiming a windowed build waits for
  that build, exactly as it waits for one still compiling.
- The interval is read on the **site clock** — the timezone in
  *Settings*, or the server's local zone when none is set (see
  [Site configuration](#/docs/site-configuration)). Rows keep their UTC
  timestamps; only the window's "now" is local.
- Windows apply to **every** dispatch: a webhook push, a manual yaml
  trigger and the manual form alike. A window is a property of the stage,
  not of the trigger, and nothing bypasses it. (The manual form itself has
  no window field — it types raw commands, so its stages run as soon as
  their dependencies are done.)

### Spelling

Two times `HH:MM` around a dash, read in 24-hour time:

| Window | Meaning |
|--------|---------|
| *(omitted)* | Any time — the stage is claimed as soon as its dependencies allow. |
| `"08:00-18:00"` | Starts between 08:00 and 18:00. |
| `"22:00-06:00"` | Wraps over midnight: starts at 22:00 or later, **or** before 06:00. |
| `"00:00-24:00"` | The whole day — the same as omitting it, spelled out. |

The start is included, the end excluded (`"22:00-06:00"` is open at 05:59
and closed at 06:00). There are no weekdays and no cron: a window is a
daily interval, and anything more elaborate belongs in the command.

The yaml is validated when it is read: a bad clock (`"22:00"`), a
zero-length interval (`"22:00-22:00"`, which would never open), a
one-digit hour (`"6:00-7:00"`) or junk (`"nighttime"`) fails the dispatch
with the offending field named, rather than quietly leaving the stage
runnable at any hour.

## Stage filters

A window says *when* a stage may run; `only:` says *for which events and
branches*:

```yaml
matrix:
  - tags: [cpu]
    build:      { command: "make -j8" }          # every dispatch
    unit:       { command: "ctest -L unit" }     # every dispatch
    regression:
      use: [heat, poisson]
      only:
        push:
          branches: [master, develop]            # glob patterns
          tags: ["v*"]                           # pushes of a tag
        merge_request:
          branches: [master]                     # the MR's TARGET branch
```

The regression suite is the slow one, so this reads "run it for a push to
`master` or `develop`, for a push of a `v*` tag, and for a merge request
that targets `master`" — while the build and the unit tests keep running
on every branch. The shape follows GitHub Actions: the filter is per
event, so push and merge request can name different branch lists.

`only:` is available on `build`, `unit`, `performance` and `regression`.
On a preset it is refused: a preset is a command, not a schedule — use
`use:`/`disable:` to select cases and the entry's `regression.only` to
schedule them.

### How a filter is matched

- **No `only:`** — the stage runs for every dispatch. That is what every
  yaml written before the field existed means, so nothing changes
  silently.
- **Naming one event runs that event only.** A `merge_request:` block
  alone never runs the stage on a push, and a `push:` block alone never
  runs it on a merge request.
- **An event block with no `branches`/`tags`** is a parse error: it could
  only ever match nothing, which is never what was meant.
- **A tag push is a push.** `push.branches` matches a branch push,
  `push.tags` a tag push; a tag push never matches a branch pattern and a
  branch push never matches a tag pattern.
- **A merge request matches its target branch** — where the code would
  land, not the feature branch it comes from. `tags:` under
  `merge_request` is a parse error.
- **Patterns**: a literal name, `*` (any run without `/`), `**` (any run,
  `/` included), `?` (one character). The whole name must match, so
  `release` does not match `release/1.2` — `release/**` does.

| Filter | Push to `master` | Push to `feature/x` | Push of tag `v1.2` | MR into `master` |
|---|---|---|---|---|
| *(none)* | runs | runs | runs | runs |
| `push: {branches: [master, develop]}` | runs | — | — | — |
| `push: {branches: ["release/**"]}` | — | — | — | — |
| `push: {tags: ["v*"]}` | — | — | runs | — |
| `merge_request: {branches: [master]}` | — | — | — | runs |
| both blocks above | runs | — | runs | runs |

### What a filtered stage looks like

The stage stays in that dispatch's task graph, in its own status:
**`ignored`** (⇢). It never runs and is never queued, so it has no log and
no run of its own, but the matrix cell and the task page both show it —
the reason is in the cell's tooltip and in the stage's row:

> ⇢ ignored — filtered: only push to master, develop; this is a push to
> feature/x

`ignored` is not a verdict on the code, like `cancelled`: the stage was
never meant to run for this event. A **stage behind an ignored one is
`skipped`** instead of ignored — it *would* have run, the stage it needs
did not — and it carries the same reason. That is how a filter on `build`
takes unit, performance and regression along: they read `skipped`, the
build reads `ignored`.

An `ignored` stage has no run, so its cell opens the stage's task page
instead of a run (the reason is there in full, and the graph shows the
stage greyed out). A commit whose every stage is ignored is a normal
dispatch: the cells say `ignored` and each explains itself.

### Manual dispatches

The *Run* page's "Test yaml matrix" button has a **Respect the yaml's
stage filters** checkbox, on by default: a manual run is a stand-in for a
push to the ref's branch, so a `master`-only regression stays out on a
feature branch and runs on `master`. Uncheck it to run every stage
regardless — the checkbox is there because "the regression did not run"
is the one outcome a hand-started run should never explain silently.
A commit id names no branch, so nothing is filtered for one either
(a short hex name is treated as a commit id). The hand-typed command form
(`POST /api/jobs/manual`) never filters: it does not read the yaml.

## Artifact files

A stage command (unit or a regression preset) may produce structured
result files — by default the googletest XML (`--gtest_output=xml:`)
or JSON (`--gtest_output=json:`) format, which the test binary writes
itself. A run can produce several of them; `artifacts` accepts a single
path or a list:

```yaml
unit:
  command: "./build/unit_tests --gtest_output=xml:build/test_detail.xml"
  artifacts: "build/test_detail.xml"
```

```yaml
unit:
  command: "ctest --output-junit junit.xml && ./build/extra_tests --gtest_output=json:build/extra.json"
  artifacts: ["build/test_detail.xml", "build/extra.json"]
```

When `artifacts` is set, the runner reads every configured file back after
the command and:

- stores each one **verbatim** as its own run artifact, and
- extracts only the aggregate counts (total / failed / skipped) from each
  file's root attributes, **summed across all files**, for the matrix cell.

The per-case list — name, status, duration, failure message — is parsed
**in the browser** when you open the run's detail page; the server never
interprets individual cases. Every stored artifact file is parsed by its
default name/format; files that are missing or unrecognized are skipped
(noted in the stage log) and do not fail the run — it still records the
command's exit status. Paths are relative to the stage's working
directory (absolute paths work too).

For the **unit** stage the parsed counts matter to the verdict: failed
cases in the artifact file fail the run even when the command exited zero
(ctest-style wrappers can swallow the test binary's exit code). For
**regression presets** the files are display-only — the case's verdict is
its command's exit status (see Pass / fail of a case).

### Build artifacts

The **build** stage accepts the same `artifacts` field, with different
semantics: the files are stored **verbatim** and never parsed — the build's
verdict is its command's exit code alone (a results-looking file fetched
from a build cannot flip the cell to failed).

```yaml
build:
  command: "cmake . && ninja"
  artifacts: ["build/.ninja_log", "build/compile_commands.json"]
```

Any file the build leaves behind works — logs, `compile_commands.json`,
size reports. As with the test stages, paths are relative to the build's
workdir and each file is capped at 8 MiB at fetch time.

### Performance artifacts

The **performance** stage accepts the same `artifacts` field as unit, with
the build stage's semantics: the files are stored **verbatim** as
**series** artifacts. The runner does not read them — the verdict is the
command's exit code alone. A benchmark reports a measurement, not a pass
or a fail; a results-looking file fetched from a benchmark cannot flip the
cell to failed (a benchmark that *does* detect a regression exits
non-zero, which fails the run as any stage's exit code would).

The *Performance* page does not plot every series file, only the
**reports** among them: JSON documents in the format below. A report names
the benchmark's cases and metrics; the server (`server/performance`) reads
the reports of every run in the window, aggregates them, and serves the
history; the page draws one scatter per case — the metric over the
commits it was measured on. A series file that is not a report (a log, a
plot figure) is ignored.

#### The report format

A report is the **Google Benchmark JSON** file, the one
`--benchmark_format=json` writes:

```sh
performance:
  command: "./bench --benchmark_format=json --benchmark_out=perf.json"
  artifacts: ["perf.json", "bench.log"]
```

```json
{
  "context": {
    "date": "2026-11-21T22:41:45+08:00",
    "host_name": "Mac-mini.local",
    "library_version": "1.0.0",
    "library_build_type": "release",
    "num_cpus": 10
  },
  "benchmarks": [
    {
      "name": "BM_EamHash/0",
      "run_name": "BM_EamHash/0",
      "label": "force",
      "iterations": 200,
      "real_time": 56.736,
      "cpu_time": 56.721,
      "time_unit": "ms",
      "atom_steps/s": 282007.37,
      "atoms": 16000,
      "ns/day": 1.5228
    }
  ]
}
```

How it is read — one translation, applied identically by the server (for the
history and the analysis) and by the browser (for the run page):

| In the file | Becomes |
|---|---|
| `context.date` | the chart's **x axis** — when the benchmark measured, RFC 3339. Without a usable date the commit's arrival time stands in. |
| `context.host_name`, `library_version`, `library_build_type` | labels shown next to the run's table only. |
| one `benchmarks[]` entry | one **case**, named by its `name` (falling back to `run_name`). |
| `real_time` / `cpu_time` | metrics **`time/real`** and **`time/cpu`**, in the file's `time_unit`, **lower is better**. |
| any other numeric field (`atom_steps/s`, `atoms`, `ns/day`, …) | a metric of the same name, unit `"1"`, higher is better — the file gives no unit, and inventing one would be worse than leaving it out. |
| `name`, `run_name`, `family_index`, `per_family_instance_index`, `run_type`, `repetitions`, `repetition_index`, `threads`, `iterations`, `label`, `time_unit`, `error_*`, `big_o`, `complexity`, `aggregate_*` | **metadata**, not measurements: plotting "iterations" would say nothing about the code. |
| an entry with `error_occurred: true` | a **failure** with its `error_message`; it produces no point, and the run page lists it. |
| two entries of one name (one per repetition) | one case; the first measurement of a metric wins in the report, and the history folds the repeated entry as its own sample. |

A file is read as a report when it is a JSON object carrying a `benchmarks`
array. If it claims to be a report and is malformed — an entry that is not an
object, a case with no name, an entry with no numeric field — the page lists it
under "could not be read as a report" with the reason. JSON without a
`benchmarks` array is not a report and is ignored silently.

The file name is free — list it under `artifacts:` like any other:

```yaml
performance:
  command: "./bench --json perf.json"
  artifacts: ["perf.json", "bench.log"]
```

Each file is still an ordinary artifact, downloadable from the run's
detail page, and each run still passes or fails on the command's exit
code.

#### What the Performance page plots

- **One chart per case** — different cases are different experiments, and
  their values would not share a y axis.
- **One colour (trace) per test environment**, one marker per commit.
- **x is the report's `date`**, y the metric's value; the y axis carries
  the unit and the direction (`higher is better` / `lower is better`).
- A commit measured more than once (a retry, a manual re-run) is one
  marker at the **median** of its measurements, with the sample count in
  the hover. The median rather than the mean: a rerun that differs usually
  means the machine was busy, not that the code changed.
- The page reads the last 180 days by default; the window, the machine
  and the metric are selector options. A site that configures its code
  repository shows only that repository's history.

#### The run detail page

A performance run's detail page parses its series files **in the
browser** and renders each report as a case × metric table — the same
treatment the unit stage's results files get: one row per case, one
column per metric, each value with its unit, and `↑` / `↓` on the column
depending on which direction is the good one. A series file that is not
a report is skipped silently; one that claims to be a report and is
malformed is listed with its reason. Nothing is stored: the page reads
the artifacts it already has.

#### Analyzing the history

The **Analyze history** button folds the current window into one
**summary file** and keeps it on the server (object storage, with a
metadata row). Unlike the live page, which reads at most a couple of
thousand artifacts per request, the file is made to be read offline:

```json
{
  "schema": 1,
  "generatedAt": "2026-9-02T00:00:00Z",
  "window": { "days": 180, "since": "2026-03-06T...", "environmentId": 2 },
  "cases": [
    { "name": "nvt-1000",
      "metrics": [
        { "name": "throughput", "unit": "step/s", "better": "higher",
          "environments": [
            { "environmentId": 2, "environment": "gpu-a100",
              "points": [ { "at": "...", "commitId": 11, "sha": "abc",
                            "value": 1523.4, "samples": 2 } ],
              "stats": { "count": 42, "first": 1400.0, "last": 1523.4,
                         "min": 1390.1, "max": 1540.9, "median": 1480.2,
                         "change": 123.4, "changePercent": 8.81 } } ] } ] }
  ]
}
```

- Every case, every metric, **every point** — the full series, not just
  statistics, so a reader can redraw the history without the artifacts.
- `stats` is convenience: count, first/last, min/max/median, and the
  change from the window's first measurement to its last.
- `ignored` lists the files the analysis could not read, like the live
  page does.

A new analysis **replaces** the previous one: the site has one current
summary, not a pile of overlapping windows. Download it first if you
want to keep a snapshot; the list shows the current file's window, size
and generation time.

**Chart a summary file** (any downloaded one) uploads it back and draws
it with the same charts, without reading a single artifact — useful when
the history is old or the machines are gone. An uploaded file is a view:
the page says so, and one click returns to the live history.

Regenerating the analysis is limited to **administrators and
environment owners** — the people already trusted to run tests — because
it replaces what the whole site sees. Reading the history and charting
an uploaded file stay open to every signed-in user.

### Plot artifacts (`*.plot.json` / `*.plotly.json`)

A regression case's artifacts may include **plot figures**: files whose
name ends in `.plot.json` or `.plotly.json` and whose content is a
[Plotly] figure document — a `data` array of traces plus an optional
`layout` object:

```yaml
presets:
  heat:
    command: "python3 run_heat.py --plot drift.plot.json"
    workdir: "regression/heat"
    artifacts: "drift.plot.json"
```

```json
{
  "data": [
    { "x": [1, 2, 3], "y": [2, 6, 3], "type": "scatter", "mode": "lines+markers" }
  ],
  "layout": { "width": 320, "height": 240, "title": "A Fancy Plot" }
}
```

When you open the run detail page, every plot artifact is fetched and
rendered as an interactive chart (zoom, hover, legend toggle — the
standard Plotly toolbar). The document is passed through almost verbatim:
every [Plotly trace type] (scatter, bar, heatmap, 3D surface, …) works,
and the file's `layout` wins over the defaults. A malformed file shows its
error inline and still downloads from the artifacts table.

**Size.** The height is the file's to choose: `layout.height` is drawn as
written (a bare root-level `height` is honoured too, for hand-rolled
exports), inside loose bounds of 120–2000 px so a hairline or a runaway
value is not taken literally. A document that names no height gets 480 px
— taller than Plotly's own 450, because a chart on this page spans a
thousand pixels and a shorter default reads as squashed. The width is
always the container's: a `layout.width` in the file is dropped rather
than allowed to overflow the page. The label above each chart states the
height it was drawn at and where it came from — `800 px (from the file)`,
`480 px (default)`, or `(capped from 4000)` — so a figure that looks
wrong says why without anyone having to read the JSON.

The **name is what decides**, case-insensitively: only those two suffixes
are charted, because the alternative — fetching every JSON artifact and
checking its shape — would download a run's whole results files and pull
in the 3.5 MB renderer just to find out they are not figures. A figure
stored under another name (`results/nvt-compare.plotly.json` is fine;
`results/figure.json` is not) simply appears in the artifacts table like
any other file.

[Plotly]: https://plotly.com/javascript/
[Plotly trace type]: https://plotly.com/javascript/chart-studio/

Plot files are ordinary artifacts otherwise: stored verbatim, capped at
8 MiB, downloaded with the zip bundle, and irrelevant to the case's
verdict (the exit code decides, as always). They also work on unit and
build runs — the detail page charts them wherever they appear.

### HTML artifacts (`*.html`)

An artifact whose name ends in `.html` (or `.htm`) is shown as the page it
is: press *View* on its row in the artifacts table and the preview dialog
opens on the rendered page — with a *Source* switch for the markup, a link
to open it in a tab of its own, and a line saying it runs sandboxed. A test
that writes a Plotly HTML export, a coverage report or a self-contained
results page therefore needs nothing beyond listing the file:

```yaml
unit:
  command: "pytest --html=report/report.html"
  artifacts: ["report/report.html"]
```

The same naming rule as plots applies — only those two suffixes render, and
the dialog says so (*Preview* is the view they open on). The rendered page
is served by `GET /api/test-artifacts/{id}/raw`, the artifact endpoint's
view-don't-save form: the same bytes as the download, with a type the
browser renders instead of saving, and for HTML a sandbox.

**Why the sandbox matters.** An artifact is a build product: its content
comes from the code under test, not from md-builder. Rendered from this
site's own origin, a page's scripts could call the API with your session
(the session cookie is HttpOnly, which keeps it from being *read* — not
from being *used*). The response therefore carries
`Content-Security-Policy: sandbox allow-scripts …` without
`allow-same-origin`, and the frame repeats that list: the page's scripts
still run (a Plotly export has to, that is what makes it a page), but from
an opaque origin that can read no cookie or storage, and whose requests
carry no credentials. A report that leans on `localStorage` for its UI
state will degrade in the preview; download it and open it locally if you
need the full thing. SVG is deliberately *not* previewed for the same
reason — it is script-capable too — and neither are archives or binaries:
those stay downloads.

HTML artifacts are ordinary artifacts otherwise: stored verbatim, capped
at 8 MiB, and downloaded with the zip bundle. Like plots, they work on
build, unit and regression runs alike, and they never affect a stage's
verdict.

### Markdown artifacts (`*.md`)

An artifact whose name ends in `.md` (or `.markdown`) opens in the preview
dialog as a rendered document — headings, lists, tables, fenced code,
links — with a *Source* switch for the plain text:

```yaml
unit:
  command: "./tools/report.sh > report/summary.md"
  artifacts: ["report/summary.md"]
```

It is rendered by md-builder itself (the same renderer the built-in docs
are shown with), which builds DOM nodes directly: the file's bytes are
never handed to the browser as markup, so a `.md` file needs no sandbox —
nothing in it can script the page — and only those two suffixes get the
rendered view. The rendered document is a reading convenience: the file is
still stored verbatim, and downloads as it is.

Like a plot or a page, it is a display artifact: it is not one of the
result formats the matrix counts, so listing one never changes a stage's
verdict. It is how a run's own notes, a summary a script wrote or a
per-case report reach the person reading the run.

### Downloading artifacts

Every stored artifact of a run (build files, unit/regression results and
plot files) is downloadable from the run's detail page: each file
individually, or the attempt's whole bundle as one zip
(`GET /api/test-runs/{id}/artifacts/zip`). A zip of a run that produced
nothing is a `404` rather than an empty archive.

The zip that gathers a **whole test** is the task one:
`GET /api/tasks/{id}/artifacts/zip` bundles the latest attempts of the
task and every node under it — the task's own files at the archive root,
each descendant's under a directory named after it (`regression-heat/…`,
built from the node key with `:` replaced by `-`). Asking for the
regression container therefore downloads every case's files in one
archive, while asking for a single case downloads just that case. Retired
nodes are excluded: their files belong to an earlier graph shape.

File contents live in the configured S3-compatible object store (see
[Object storage](#/docs/object-storage)); a read whose object is missing is
a `404`, a backend failure a `502`.

## Validation rules

- `version` must be 3; `matrix` must be non-empty.
- Each entry needs non-empty `tags` and at least one of `unit` /
  `performance` / `regression` (or its presets expansion), with a
  `command`.
- Every `window` must be `"HH:MM-HH:MM"` with two-digit clocks, a
  non-empty interval and a start before its end (wrap over midnight is
  fine) — see [Spelling](#spelling).
- Every `only:` block must name `push` and/or `merge_request`, and each
  event block must list at least one non-empty `branches` or `tags`
  pattern; `tags` is refused under `merge_request` and `only` is refused
  on a preset — see [Stage filters](#stage-filters).
- Duplicate tag sets across entries are rejected.
- `build.command` is required (the entry's own or `defaults.build`).
- Unknown fields are rejected (e.g. the removed `build.generator` /
  `cmake_flags` / `threads`).
- Every preset needs a `command`; names in `use` / `disable` must
  reference defined presets.
- `variables` names must be shell identifiers, must not start with
  `MD_`, must not repeat an `env` name of the same entry and must not
  form a reference cycle (see [Variables](#variables)).

Invalid YAML fails dispatch: the push is recorded and
`dispatchError` surfaces in the webhook response (see
[Webhooks](#/docs/webhooks)), but no tasks are created. The same message
is stored on the commit row, so the dashboard shows it in the commit's
**graph** column (a warning triangle: hover or click for the text) —
which is also what an entry matching no enabled environment reports.

Because matching is site-wide, a column may be a machine someone else
registered: each environment column of the dashboard names its owner under
the environment name (see [Test environments](#/docs/environments)).

## What the runner does

Each matched entry becomes a task graph (see
[Runner and tasks](#/docs/runner-strategy)); the stages run in order:

1. **clone**: the *server* clones the code repository at the pushed
   commit, packs the working tree into a tarball and extracts it on the
   environment into ~/.md-builder/tasks/<sha12>/code. The env setup
   script is written into the task dir.
2. **build**: a generated script exports MD_COMMIT, MD_ENV_NAME,
   MD_ENV_TAGS, MD_TASK_DIR, MD_CODE_DIR plus the yaml env variables,
   sources the env setup script (if any), exports the expanded yaml
   variables and runs the build stage in its working directory.
3. If the build (or the clone) ends without passing — it failed, it timed
   out, or it was itself reported `skipped` — the dependent test stages are
   marked **skipped**, with the reason in their summary and one line in
   their log, and the dashboard says so.
4. **unit**: the stage command runs in its working directory under its
   timeout; the full output streams into the task log and the outcome
   is stored as the attempt's test run.
5. **performance**: the same shape as unit, but its artifact files are
   kept as series artifacts rather than parsed for counts — the ones
   carrying a report `schema` are what the Performance page plots (see
   [Performance artifacts](#performance-artifacts)) — and a `window` may
   hold the node until the interval opens (see
   [Scheduling windows](#scheduling-windows)).
6. **regression: one task per selected preset** — each case command
   runs after the build (exporting MD_CASE), collects its own artifact
   files and records its own run; the matrix cell shows the container's
   rollup across cases.

A graph can also stop short of an outcome for a reason that is not about
the code: when a newer dispatch of the same revision drops it under the
site's `fork_cancel` policy, the stages it had not finished read
**cancelled** — they were never judged, and the cell, the graph and the
run page say so rather than showing a failure (see
[Site configuration → Repeated commits](#/docs/site-configuration)).
The same is true of work stopped by hand from the run page or the task
page: the stage that was cancelled reads cancelled, and the stages that
were waiting on it — which can never run now — read **skipped**, with a
summary naming the cancelled task (`upstream task build was cancelled`).
Like `skipped`, cancelled counts as *not passed* in the roll-up, so a
graph with a cancelled stage still settles to an outcome.

## Custom summaries

A stage command may print a summary line on stdout:

```
MD-BUILDER-SUMMARY: all 8 tests passed, max rel err 3.2e-7
```

The text after the prefix becomes the run summary shown on the dashboard.
Without it, the summary is the exit code plus the last lines of the stage
log (truncated to 500 characters). For a regression case the summary
line becomes that case's run summary. A timed-out stage keeps the
timeout's wording instead: what a killed command printed on its way out is
the tail of the summary, not the summary itself.

## Running the matrix locally

`md-builder run` runs one matrix entry **on the machine it is started on** —
no server, no database, no SSH, no clone. It is **offline**: it contacts
nothing, reports nothing, and leaves no trace outside its artifact directory,
so it works with no network and its outcome is exactly what it prints and
writes. Start it in a directory that already holds the code and the yaml (the
clone is taken as done):

```sh
md-builder run                        # asks which entry, then runs it
md-builder run -entry cpu,mpi         # a named entry (its tags), no prompt
md-builder run -list                  # list the entries and exit
md-builder run -stage unit,regression # only these stages
md-builder run -artifacts /tmp/out    # where the artifacts go
md-builder run -keep-going            # run independent stages after a failure
```

| Flag | Meaning |
|------|---------|
| `-yaml PATH` | the file to read (default `md-builder.yaml` in the code dir) |
| `-dir PATH` | the code directory (default: the working directory) |
| `-entry TAGS` | the entry's tags, comma separated; omitted = ask |
| `-artifacts DIR` | default `.md-builder-run/artifacts` under the code dir |
| `-stage LIST` | `build`, `unit`, `performance`, `regression` (`perf` works too) |
| `-commit SHA` | `MD_COMMIT` (default: `git rev-parse HEAD`, empty without a repo) |
| `-timeout SECS` | override every stage timeout |
| `-keep-going` | don't skip the stages behind a failed one |

Stages run through the runner's own script generator, so a command sees what
it would see on an environment: the built-in `MD_*` variables (`MD_CODE_DIR`
is the code directory, `MD_TASK_DIR` the artifact directory), the entry's
`env` and `variables`, the workdir semantics above and one `timeout` wrapper
per command. The graph's rules carry over: a stage behind a failed one is
skipped (and the run exits non-zero), `build` gates the test stages when the
entry has one, and the regression cases run in preset order — the one
deliberate difference from a dispatched graph, which runs them in parallel.

Each stage writes to its own directory under the artifact directory —
`build/`, `unit/`, `performance/`, `regression_case-<name>/` — holding its
command output in `output.log` plus every file the yaml lists under
`artifacts`, copied out of the stage's workdir. A missing artifact file is a
note in the log, not a failure: the same rule the runner applies.
