# brev-scaleset

Provisions one [Brev](https://brev.nvidia.com) instance per queued GitHub Actions
job, and tears it down when the job finishes.

> The name is a placeholder — the project is being renamed.

## What it does

It listens for GitHub `workflow_job` webhooks. When a job is queued on a runner
label it owns, it mints a one-shot JIT runner config, boots a Brev instance with
that config baked into its startup script, and deletes the instance once the job
completes.

```
workflow_job: queued ──> generate-jitconfig ──> brev create brev-job-<id>
                                                        │
                                          runner registers, job runs
                                                        │
workflow_job: completed ───────────────────────> brev delete brev-job-<id>
```

One instance per job. Jobs pay the full boot time, which is minutes — this is
not a warm pool. Cleanup permanently deletes the workspace and its associated
volumes; do not store anything there that needs to survive the job.

## How it works

Webhooks are the fast path, not the truth. Deliveries get missed and the process
can restart mid-provision, so nothing learned from a webhook is assumed
complete. Every five minutes a sweep re-derives the real state:

1. `brev ls` lists instances; those named `brev-job-*` are ours.
2. The job ID in the name identifies the job, so the sweep asks GitHub whether
   that job is still queued or running.
3. Anything finished gets deleted.

The job ID in the instance name is the key everything reconciles on. The only
state kept is which jobs have instances and which repository each belongs to —
one SQLite row per in-flight job, in the file given by `-db`.

That row does two jobs: it is the dedup (the insert is the lock, so a
redelivered `queued` event loses the race rather than starting a second
instance), and it gives the sweep the repository it needs to ask GitHub about an
instance it finds in brev. Both survive a restart, which matters because
deploying somewhere that reschedules the process would otherwise orphan a
running instance.

### Webhook actions

`workflow_job` has exactly four actions, and only one of them does work:

| `action` | meaning | behavior |
|---|---|---|
| `queued` | the job can be taken right now | provision, `202` |
| `in_progress` | a runner picked it up | log only, `204` |
| `completed` | the job is over | delete the instance, `204` |
| `waiting` | protection rules are holding it | ignore, `204` |

`waiting` means the job is blocked on required reviewers or a wait timer, so a
runner would not help. `in_progress` and `completed` are the only signals that
provisioning worked — there is no API to set a job's status, because that
belongs to the runner.

The handler always acks before doing work: `brev create` takes minutes and
GitHub times out at 10 seconds.

## Requirements

- [pixi](https://pixi.sh) for the Go toolchain (or any Go ≥ 1.27.4)
- The `brev` CLI, plus a Brev API key in the environment as `BREV_API_KEY`.
  Every `brev` invocation inherits it, so no `brev login` is needed. Without
  one, the CLI's stored login is used and a warning is logged at startup.
- A GitHub token with, at minimum:
  - **Actions: write** — to generate JIT runner configs and cancel runs
  - **Checks: write** — to report provisioning failures
- A URL GitHub can reach, to deliver webhooks to

## Usage

```sh
pixi run go run . \
  -secret "$GITHUB_WEBHOOK_SECRET" \
  -token  "$GITHUB_TOKEN" \
  -label  brev \
  -type   g5.xlarge
# BREV_API_KEY is read from the environment, not passed as a flag.
```

| flag | default | meaning |
|---|---|---|
| `-addr` | `:8080` | listen address |
| `-secret` | `$GITHUB_WEBHOOK_SECRET` | webhook secret; required |
| `-token` | `$GITHUB_TOKEN` | GitHub API token |
| `-label` | `brev` | only jobs with this runner label get an instance |
| `-type` | `g5.xlarge` | Brev instance type(s), comma separated for fallback |
| `-db` | `brev-scaleset.db` | SQLite state file |

The webhook endpoint is `POST /webhook`.

## Setup

### 1. Point a webhook at it

On the repository or organization, add a webhook:

- **Payload URL** — `https://your-host/webhook`
- **Content type** — `application/json`
- **Secret** — the same value as `-secret`
- **Events** — *Workflow jobs* only

### 2. Label your jobs

A job only gets an instance if its `runs-on` includes the configured label.
Without this filter every `ubuntu-latest` job in the repo would get one.

```yaml
jobs:
  test:
    runs-on: [self-hosted, linux, brev]
    steps:
      - uses: actions/checkout@v4
      - run: make test
```

The runner is created with the job's own labels, so it always matches the job it
was created for.

## Docker

```sh
container build -t brev-scaleset .   # or: docker build -t brev-scaleset .
```

Multi-stage, built on the [pixi image](https://github.com/prefix-dev/pixi-docker).
The build stage uses the `default` environment for the Go toolchain; the runtime
stage copies only `prod`, which holds brev alone. That split is the point: Go is
271MB of the default environment's 316MB, and `prod` is 36MB.

The runtime entrypoint is pixi's `shell-hook`, which activates `prod` so `brev`
is on `PATH` for the service to exec. The environment has to stay at
`/app/.pixi/envs/prod`, because the hook hardcodes that prefix.

`GITHUB_WEBHOOK_SECRET`, `GITHUB_TOKEN` and `BREV_API_KEY` all come from the
environment, so the default command needs no flags beyond the database path:

```sh
container run -p 8080:8080 \
  -e GITHUB_WEBHOOK_SECRET=... \
  -e GITHUB_TOKEN=... \
  -e BREV_API_KEY=... \
  -v brev-state:/data \
  brev-scaleset /app/brev-scaleset -db /data/brev-scaleset.db
```

That volume is not optional: without it the state file lives in the container's
writable layer and is lost on every deploy, which is exactly the restart case the
`prod`-less state file is meant to survive. See [Persistence](#persistence).

## Failure handling

A job that never gets a runner has its run cancelled, and its instance is
deleted. Two paths lead there:

- `brev create` or `generate-jitconfig` fails outright
- the instance comes up but the job is still `queued` after 10 minutes

Cancelling is the only way to clear such a job. Its status belongs to the
runner, so there is no API to fail it directly, and no runner will ever arrive
to move it — it would sit queued forever. A `timed_out` check run on the commit
records why.

**Cancelling a run cancels its sibling jobs too.** That is accepted here: a run
with one stuck job is not going to finish on its own. If your workflows put
unrelated jobs in the same run, this is the behaviour to reconsider.

## Persistence

The state file is one small SQLite table, written with
[`modernc.org/sqlite`](https://github.com/modernc-org/sqlite) — pure Go, so
cross-compiling for linux/amd64 needs no C toolchain.

```sql
CREATE TABLE instances (
  job_id  INTEGER PRIMARY KEY,
  repo    TEXT    NOT NULL,   -- "owner/name"
  started INTEGER NOT NULL    -- unix seconds
);
```

**On fly.io this needs a volume.** Machine root filesystems are ephemeral, so
without one the database is lost on every deploy and the restart protection
does nothing. Volumes are pinned to a single machine and region, which is fine
here: a webhook receiver that provisions per delivery wants one instance
anyway, since two would each dedup deliveries independently and race to create
the same runner.

## Limitations

- **A missed `queued` webhook is not recovered.** The sweep handles finished
  jobs, not missing ones. The job sits visibly queued.
- **A `brev create` that fails after the instance exists leaves the record in
  place** until the sweep finds and deletes the instance, or drops the record
  after 20 minutes if nothing was ever created. Both are intentional: the two
  cases are indistinguishable from here, and keeping the record is what lets
  the sweep clean up an orphan.
- **Only `linux-x64` runners.** The startup script fetches the `linux-x64`
  actions-runner build unconditionally.
- **Runner group is hardcoded** to `1` (Default), and the runner version to
  `2.338.2`.
- **No warm pool.** Every job waits for an instance to boot.
- **Untested against real Brev and GitHub.** The CLI invocations were written
  from `brev --help`; no live run has been done. The store is covered by tests;
  the brev and GitHub calls are not.

## Development

```sh
pixi run go build ./...
pixi run go vet ./...
pixi run test        # pixi task: go test ./...
```
