# ReproQ Worker Roadmap

## Current baseline

[Worker v0.0.150](https://github.com/adpena/reproq-worker/releases/tag/v0.0.150)
and [Django SDK 0.1.539](https://pypi.org/project/reproq-django/0.1.539/)
are the released pair. SDK 0.1.539 defaults to v0.0.150. Use the explicit
tag and platform artifact checksum for deployment. The SDK's installer
metadata owns its default Worker pin.
The worker uses protocol 2 and checks the schema-v2 queue
contract before taking work. Committed Django migrations own that schema.
The Go queue uses `REPROQ_DATABASE_URL`, and Python tasks keep their separate
business `DATABASE_URL`. See [configuration and compatibility](../../README.md).

Worker v0.0.146 includes the expiry preview change from `98ace75`.
`reproq prune expired --dry-run` reports candidates for finalization or
deletion. An actual prune reports deletions.

## Available capabilities

Worker 0.0.147 introduced scoped automatic lease recovery, a read-only eligibility
probe for idle queues, and on-demand PostgreSQL connections in low memory mode.
Worker 0.0.148 and SDK 0.1.536 add optional
[notification-assisted waiting](../notification-waiting.md). Notifications retain
bounded recovery polling and require a dedicated PostgreSQL session; enabling
them is not automatically a memory or query-rate reduction. Consumer activation
and resource qualification remain separate from package availability.

Worker 0.0.149 checks live shared-key capacity in both the read-only idle probe
and Claim. A backlog blocked by a committed lease can
skip the empty claim transaction. Claim still acquires advisory locks and
rechecks capacity before taking work. The polling bounds cover completion,
expiry and missed notifications.

## Next work

Compare bounded polling and notification-assisted waiting on otherwise
identical workloads. Record queue delay, empty claims, database connections,
idle memory and recovery after missed notifications. Include overlapping
consumers and shared task keys before assigning a performance benefit.

For Linux cohosting, measure the worker and its task subprocesses separately.
Record process PSS and anonymous RSS and sample cgroup memory, CPU throttling
and web latency before and during realistic tasks. Configured concurrency
bounds simultaneous task executors. Measure their descendants and thread
counts separately. Go's container-aware `GOMAXPROCS` applies
to Go execution only. On a fractional CPU quota, use the runtime default as
the baseline and measure a reversible `GOMAXPROCS=1` candidate before changing
a deployment. A Go memory limit has its own heap and GC tradeoff and leaves
Python memory outside its accounting.
[Go container scheduling](https://go.dev/blog/container-aware-gomaxprocs) ·
[Go garbage collection](https://go.dev/doc/gc-guide) ·
[Linux cgroup v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)

Use blocking notifications with a bounded durable scan for delayed jobs and
missed notifications. Keep the separate lease recovery timer. Measure the steady idle scan rate
and pickup latency before changing the bounds. Check the CPU profile before
adding a runtime or compiler optimization.

1. For the next candidate, run `make check` with the Go patch in
   `go.mod` and the pinned linter. Run `make test-integration` against an owned
   loopback PostgreSQL test database prepared by the matching Django migrations.
   Keep the expiry preview and retained-callback regression checks in the gate.
2. Rehearse the candidate worker and SDK together. Record their exact source
   or artifact identities, protocol and schema checks, selected Python
   interpreter, and an end-to-end task receipt on the target runtime. Exercise
   the queue and business DSNs separately. [Executor contract](../../README.md#executor-python-selection)
3. When ready to release, build and verify the checksummed assets from a
   reviewed tag. Review the draft and its runtime evidence before publication.
   [Release procedure](../../DEPLOYMENT.md#3-manual-release-workflow)
4. After publication, update downstream pins and rehearse deployment and
   rollback with the matching worker and SDK. Confirm the active worker
   identity and a canary task before expanding the rollout.

## Completed work

The original phases for correctness, operability, security, and CLI coverage
are recorded in the [historical backlog](BACKLOG.md). It contains the completion
dates and acceptance criteria for BL-001 through BL-014.
