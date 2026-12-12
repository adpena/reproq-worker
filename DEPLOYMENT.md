# Reproq Deployment & Release Guide

This document outlines the strategy for building and releasing the Go worker binaries to support the `reproq install` command.

## 1. Release Naming Convention
To ensure the `reproq-django` install command can find the correct binary, assets in GitHub Releases must follow this pattern:
`reproq-{os}-{arch}` (optionally with `.exe` for Windows).

The canonical builder records its supported platforms and exact asset names in
the output manifest and checksum set.

## 2. Canonical artifacts

Follow the [README release instructions](README.md#-installation).
`scripts/build_releases.sh` is the sole build-policy and platform-list authority;
`go.mod` selects the exact compiler patch and the CLI's `Version` constant selects
the worker version. Use `make build` only for a local development binary.

## 3. Manual release workflow

The existing `.github/workflows/release.yml` runs only by manual dispatch. It
requires a separately reviewed existing tag matching the source and creates an
unpublished draft from canonical artifacts. It refuses an existing release.
Review local checks, artifacts, checksums, and runtime evidence before a separate
publication decision. It does not publish automatically when a tag is pushed.

Promote a reviewed draft with the same artifact directory and the trusted
manifest and checksum-set SHA-256 values from qualification:

```bash
scripts/publish_release.sh adpena/reproq-worker v0.0.147 dist/tagged-candidate \
  "$MANIFEST_SHA256" "$CHECKSUMS_SHA256"
```

The command compares the remote tag, uploaded asset digests, and local bundle
before promoting the draft. It verifies the public release and preserves the
existing `latest` pointer. In the official repository, that pointer stays at
v0.0.144 for SDK 0.1.530. Current SDKs install the exact Worker tag they qualify.
Assign one operator for promotion and leave the draft, assets, tag, and latest
pointer alone until readback completes. If a publication response is uncertain,
inspect the release and pointer before taking further action.

## Runtime container

After building a canonical bundle from the clean committed source:

```bash
make container-build ARTIFACTS=dist/candidate IMAGE=reproq-worker:local
# Optional explicit Docker target; the manifest determines supported platforms:
make container-build ARTIFACTS=dist/candidate IMAGE=reproq-worker:local PLATFORM=linux/arm64
```

The wrapper verifies the manifest, checksum set, binary build metadata, and exact
source association before sending an owned minimal context to Docker. Docker's
`TARGETOS`/`TARGETARCH` choose an artifact listed in that manifest. The runtime-only
Dockerfile verifies copied bytes again and includes their build manifest. The
official Alpine runtime is pinned by digest; updating it requires registry and
CA-bundle verification. These commands load an image locally and never push it.

The image retains a shell and public CA bundle. As with the old
image, it contains no Django project or Python environment: install the canonical
worker in your project's own runtime for real Python task execution.

For the existing local mock worker and database:

```bash
REPROQ_CONTAINER_IMAGE=reproq-worker:local docker compose up -d worker
```

Compose uses a local image and refuses registry pulls. `make up` still starts only
the local database. Apply committed ReproQ Django migrations before starting a
worker; these commands do not run production migrations. The obsolete `loadgen`
service was removed because its `/app/loadgen` executable never existed.
Use SDK enqueue APIs to generate canonical workloads and `make bench` for owned
Go claim benchmarks; the retired synthetic Go producer bypassed that authority.

## 4. Database Migrations
ReproQ Django's committed migrations are the sole schema authority. From the
configured Django project, migrate the selected queue database:

```bash
uv run python manage.py migrate reproq_django --database <queue-alias>
```

Existing databases created by the retired Go SQL or partial historical Django
migrations require [guarded schema adoption](https://github.com/adpena/reproq-django#6-run-migrations)
before ordinary forward migrations. Drain old workers before activating fencing.
Drain queued legacy `spec_version=0` work with the old runtime before cutover,
or perform an explicitly audited reconciliation. The new worker refuses a
selected legacy task without spending an attempt; replay/retry also refuse it.
This is a deployment gate and can block a queue until an operator resolves it.
Historical terminal rows remain readable with their original bytes and hashes.
The worker performs no DDL and refuses a missing or incompatible schema contract,
including temporary or shadow relations that could retarget queue operations.

## 5. Production Supervision
The preferred method for managing Reproq in production is using **systemd**.

### Automated Setup (Recommended)
Reproq Django includes a management command that automatically generates optimized service files for your specific project environment:

```bash
uv run python manage.py reproq systemd
```

### Linux worker shutdown and recovery

For an orderly stop, have the supervisor deliver SIGTERM to the Go worker
first. Allow more than `worker.shutdown_timeout` before forced cleanup.
Signalling every process immediately can interrupt a task during its grace
period. Each executor starts in its own process group. If the worker dies
abruptly, the supervisor must clean up all remaining processes in the
dedicated service cgroup before replacement.

Rehearse on a disposable service with one slot, separate test queue and
business databases, and no other consumers. Use a 1-second heartbeat,
5-second lease and 8-second shutdown timeout to observe renewal during grace.
For systemd, inspect the fixture unit with
`systemctl show "$unit" -p MainPID -p ControlGroup -p KillMode -p SendSIGKILL -p TimeoutStopUSec`.
Verify which process receives the first signal and which descendants remain
in scope for cleanup. Record PIDs and start times for the worker, executor
and a child process.

1. **Drain.** Block a task after it commits a business effect keyed by a
   unique operation ID. Request a service stop, then enqueue another task.
   Verify lease renewal, release the first task within grace and check it
   succeeded on attempt one. The next task should remain `READY` until restart.
   Let it finish before the next case.
2. **Hard stop.** Repeat with a fresh operation ID and two allowed attempts.
   Kill only the fixture worker after commit and before acknowledgement.
   Check whether the old executor or child survives. Fail containment if
   either can still run when the supervisor declares cleanup complete.
   In a separate trial with a fresh operation ID, force a whole-service
   stop and verify the old cgroup is empty.
3. **Recover after each hard stop.** Hold restart until the old processes
   are gone and the lease has expired on the database clock.
   Use `./reproq reclaim --dry-run --json` against the isolated
   `REPROQ_DATABASE_URL` to check eligibility across that database. Restart
   with automatic reclaim enabled. Verify attempt two uses the original
   result ID and canonical spec, clears the lease on success and reconciles
   the same business effect. A permitted detached replay creates a separate run.

Other consumers can reclaim expired leases independently. Use a transaction,
provider idempotency key or reconciliation to prevent duplicate effects even
when the previous executor is gone.

## 6. Metrics/Health Hardening Runbook
Use this checklist when exposing `/metrics`, `/healthz`, or `/events` in production.

1. Bind to localhost or a private interface:
   - `--metrics-addr 127.0.0.1:9090`
2. Require bearer auth on the endpoint:
   - `METRICS_AUTH_TOKEN=...` or `--metrics-auth-token ...`
3. Restrict access by IP or CIDR when possible:
   - `METRICS_ALLOW_CIDRS=127.0.0.1/32,10.0.0.0/8`
4. Enable TLS (and optionally mTLS):
   - `--metrics-tls-cert /path/cert.pem --metrics-tls-key /path/key.pem`
   - Add `--metrics-tls-client-ca /path/ca.pem` to require client certificates.
5. Keep unauthorized rate limiting enabled:
   - Defaults are `--metrics-auth-limit 30` and `--metrics-auth-window 1m`.
6. If public access is required, front with a reverse proxy:
   - Enforce TLS and IP allow-lists at the proxy/ingress.
7. Validate the endpoint from the intended network only:
   - `curl -H "Authorization: Bearer <token>" http://127.0.0.1:9090/healthz`
8. If you must conserve memory, set `LOW_MEMORY_MODE=1` to disable the metrics/health/events server entirely.

When metrics serving is enabled, compare `reproq_exec_duration_seconds` (wall time) with
`reproq_executor_process_cpu_seconds` (user plus system CPU time). Linux also reports
`reproq_executor_process_peak_rss_bytes` when the OS provides it. The subprocess
histograms observe available usage when the OS reaps a task process, including failures.
Compatibility probes are excluded.
Linux wait accounting can include previously reaped descendants. Use cgroup memory
for total service usage and limits.

<a id="unreleased-executor-interpreter-binding"></a>

## Executor interpreter binding

Deploy matching published Go and Django SDK artifacts for the
[`--python-bin` contract](README.md#executor-python-selection). The
Django SDK binds the UV-selected interpreter by default while preserving explicit
file/CLI choices, and verifies `worker_python_bin:1` before startup. Portable
configuration can omit `worker.python_bin`; no machine path is written by init.
Keep one outer `uv run` environment for Django, web and Python task executors.
