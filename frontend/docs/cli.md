# The command line

The `md-builder` binary is both the server and its command-line tools. Running
it with no subcommand starts the server; every other action is a subcommand
whose flags follow the name:

```sh
md-builder                      # serve (the default action)
md-builder -config FILE         # serve, with a specific config file
md-builder adduser -username alice -email alice@example.com
md-builder seed -dsn ./md-builder.db
md-builder run -entry cpu

md-builder -h                   # the binary's own flags
md-builder run -h               # one subcommand's flags
```

Flags belong **after** the subcommand name — `md-builder run -entry cpu`, not
`md-builder -entry cpu run`. A subcommand exits with `0` on success and a
non-zero code otherwise, so it can be used in scripts and CI.

## `run` — run a matrix entry on this machine

The one command that needs no server. Start it in a directory that already
holds the code and a `md-builder.yaml` (the clone is taken as done) and it
executes one matrix entry's stages right there.

```sh
cd ~/src/my-solver
md-builder run                         # asks which entry, then runs it
md-builder run -entry cpu,mpi          # a named entry (its tags), no prompt
md-builder run -list                   # show the entries and exit
md-builder run -stage unit,performance # only these stages
md-builder run -artifacts /tmp/out     # where the artifacts go
md-builder run -keep-going             # run independent stages after a failure
```

It is **offline**: it connects to nothing — no server, no database, no SSH —
and records nothing anywhere. Nothing it produces reaches the server: a
benchmark report it writes does not appear in the Performance page's history,
and no matrix cell changes. That is the point: it is a check you run while
working on the code, not a recorded result. To get a result onto the
dashboard, let the server run the same entry (a push, the *Run* page's yaml
trigger, or a dispatched commit).

| Flag | Default | Meaning |
|---|---|---|
| `-yaml PATH` | `md-builder.yaml` in the code dir | the matrix file to read |
| `-dir PATH` | the working directory | the code directory — what `MD_CODE_DIR` points at |
| `-entry TAGS` | *(ask)* | the entry to run, by its tags, comma separated (`-entry cpu,mpi` matches `tags: [cpu, mpi]`) |
| `-stage LIST` | every stage of the entry | `build`, `unit`, `performance`, `regression` (`perf` is accepted for `performance`) |
| `-artifacts DIR` | `.md-builder-run/artifacts` under the code dir | where the artifacts are copied |
| `-commit SHA` | `git rev-parse HEAD`, empty without a repository | the value of `MD_COMMIT` |
| `-timeout SECS` | the entry's own timeouts | override every stage timeout |
| `-keep-going` | off | run the independent stages even after one fails |
| `-list` | off | list the entries and exit without running |

What a stage sees is what it would see on a registered environment, because
the script comes from the same generator the runner uses: the built-in `MD_*`
variables (`MD_CODE_DIR` is the code directory, `MD_TASK_DIR` the artifact
directory), the entry's `env` and `variables`, the yaml's workdir semantics
(relative paths resolve under the code directory), and one `timeout` wrapper
per command.

The graph's rules carry over too: when the entry defines a build, the test
stages wait for it; a stage behind a failed one is **skipped** and the run
exits non-zero, unless `-keep-going` is given. The one deliberate difference
is that regression cases run one after another rather than in parallel — one
terminal, and interleaved output from several cases is unreadable.

Each stage writes to its own directory under the artifact directory:

```
.md-builder-run/artifacts/
  build/                 output.log  + the files under build.artifacts
  unit/                  output.log  + the files under unit.artifacts
  performance/           output.log  + the report files (bench.json, …)
  regression_case-heat/  output.log  + the preset's artifacts
```

`output.log` is the stage's combined stdout and stderr. A file the yaml names
under `artifacts` that the command did not produce is a note in the log, not a
failure — the same rule the runner applies. A missing `timeout` command on the
machine (macOS ships it as `gtimeout`) is reported once, and the timeouts are
not enforced for that run.

## `adduser` — create an account

```sh
md-builder adduser -username alice -email alice@example.com
md-builder adduser -admin -username root -email root@example.com
md-builder adduser -username bot -email bot@example.com -password 's3cret!'
```

| Flag | Meaning |
|---|---|
| `-username` | the account's name (required) |
| `-email` | its email address (required) |
| `-password` | read interactively, without echo, when omitted |
| `-admin` | create an administrator |
| `-dsn` | the database to write (default: `database.dsn` from the server config) |
| `-config` | the server config file to read the defaults from |

`-admin` is **the only way to create an administrator**: neither the API nor
the UI can set a role, so this is also how the first account of a fresh
install is made (the setup page creates a regular account only if the database
is still empty). See
[Accounts](#/docs/getting-started).

## `seed` — demo data

```sh
md-builder seed             # populate an empty database with demo data
md-builder seed -force      # delete leftover demo tasks first
```

Writes a demo user, three environments, six commits and their task graphs —
with run history, logs and artifacts — so the dashboard, the graph page and the
run pages have something to show without a real Git repository or test
machines. It is idempotent: commits are deduplicated, and a finished cell is
left alone.

| Flag | Meaning |
|---|---|
| `-dsn` | the database to write |
| `-force` | delete the demo environments' tasks (with runs, logs, artifacts) and rebuild them |
| `-config` | the server config file to read the defaults from |

The demo artifacts live in object storage, so `seed` needs the same
`objectStorage` section the server uses.

## `serve` — the default action

```sh
md-builder                                  # listen on :8080
md-builder -config /etc/md-builder/server.yaml
```

There is one flag: `-config` names the server config file. Everything else —
where to listen, which database, how many workers, the object store, the
frontend build — comes from that file, which every key can override through an
environment variable:

| Variable | Key it overrides |
|---|---|
| `MD_BUILDER_CONFIG` | the config file itself (so `-config` can be omitted) |
| `MD_BUILDER_ADDR`, `MD_BUILDER_PORT` | `server.addr`, `server.port` |
| `MD_BUILDER_DSN` | `database.dsn` |
| `MD_BUILDER_DIST` | `dist` (the frontend build to serve) |
| `MD_BUILDER_WORKERS`, `MD_BUILDER_DISABLE_WORKER` | `worker.count`, `worker.enabled` |
| `MD_BUILDER_PUBLIC_URL` | `server.publicURL` (the GitLab login callback's origin) |
| `MD_BUILDER_LOG_PART_BYTES`, `MD_BUILDER_LOG_MAX_STORED`, `MD_BUILDER_LOG_MAX_FILE`, `MD_BUILDER_LOG_SPOOL_DIR` | the `logs` section |
| `MD_BUILDER_S3_ENDPOINT`, `MD_BUILDER_S3_ACCESS_KEY`, `MD_BUILDER_S3_SECRET_KEY`, `MD_BUILDER_S3_BUCKET`, `MD_BUILDER_S3_REGION`, `MD_BUILDER_S3_PREFIX` | the `objectStorage` section |

An invalid value is a hard error, never a silent fallback. The environment
variables are how the container image is configured; see
[Getting started](#/docs/getting-started) for the deploy.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | success — for `run`: every stage the run was meant to execute passed |
| `1` | failure — a stage failed, a file could not be read, an account could not be created |
| `2` | the command line itself was wrong (an unknown flag, a flag without its value) |

A `run` whose stage was **skipped** because an upstream one failed still exits
`1`: the run did not pass. `-list` always exits `0`.
