# Durable action workers

The API persists an approved job before returning HTTP 202. Workers claim one bounded phase at a time. The existing action state machine still owns apply, rollout, verification and rollback; leasing does not introduce a second workflow.

## Running

Use the same configuration and `CONSIZE_DATABASE_URL` secret for API and worker processes:

```sh
go run ./cmd/consize serve -config /absolute/path/config.json -addr 127.0.0.1:8080
go run ./cmd/consize worker -config /absolute/path/config.json
```

`serve` runs a worker too. PostgreSQL claims coordinate all of these processes. For the JSON `state_path` lab, run only one process: its lifetime file lock rejects a second process using that file.

Example worker settings, placed inside the existing configuration object:

```json
{
  "worker": {
    "poll_interval": "5s",
    "lease_duration": "1m",
    "heartbeat_interval": "5s",
    "step_timeout": "20s",
    "max_attempts": 8,
    "max_jobs_per_tick": 32
  }
}
```

These are the defaults. Polling must be 100ms–1m, leases 3s–5m, heartbeat at most one-third of the lease, and each phase timeout at most half the lease. Attempts must be 1–32 and batch size 1–128. Invalid settings fail startup. Each worker invokes providers serially; round-robin batches prevent early jobs from starving later ones. Adding workers increases concurrency across different jobs.

## Claim and dispatch protocol

1. Read due jobs. Lock the selected PostgreSQL row, then compare its state and revision.
2. Reject a live lease. Otherwise increment its fencing token, start a durable attempt, and commit the claim with its audit event. PostgreSQL's clock determines lease validity.
3. Inspect live provider state before deciding what to do. An expired lease is not evidence that a mutation failed.
4. Persist apply or rollback intent before its external call. Immediately before forward mutation, check the captured plan digest, recommendation expiry, fresh baseline, current foundation-policy decision, plugin release and live provider preflight. Renew ownership again before mutation.
5. Pass the stable dispatch ID, plan digest and attempt token to supporting providers in the execution envelope. Executable plugins advertise support during handshake; older protocol-v1 executables retain their original request shape and idempotent captured-plan contract. Renew the lease during a slow phase; cancel its context if renewal fails.
6. Save the phase result only if its fencing token and revision still match. Finish the attempt and release the claim. An interrupted process leaves a lease that another worker can take over after expiry.

Heartbeats do not increment the workflow revision. A legitimate state save preserves the latest heartbeat instead of overwriting it with the worker's older copy. Captured mutation intent cannot change during a state transition.

Lease ownership fences database writes. It cannot stop arbitrary external code that ignores cancellation from making a late write. Supported action providers must honor deadlines, inspect uncertain outcomes and use idempotent or optimistic-concurrency-safe mutations. The Kubernetes provider compares captured UID/spec/resources and refuses to overwrite external drift. This is durable intent plus reconciliation, not a claim of universal exactly-once network delivery or an operating-system sandbox.

## State flow

```mermaid
stateDiagram-v2
  [*] --> prepared
  prepared --> applying: persist intent
  prepared --> cancelled: operator or expired approval
  applying --> waiting_rollout: applied state confirmed
  applying --> cancelled: preflight blocked before mutation
  waiting_rollout --> verifying: rollout ready
  verifying --> verified: required checks pass
  applying --> rollback_pending: timeout policy
  waiting_rollout --> rollback_pending: failure policy
  verifying --> rollback_pending: failure or timeout policy
  rollback_pending --> rolling_back: persist restoration intent
  rolling_back --> rollback_verifying: captured state restored
  rollback_verifying --> rolled_back: recovery checks pass
  applying --> manual_intervention: drift or exhausted retries
  verifying --> manual_intervention: unresolved failure
  rolling_back --> manual_intervention: restoration conflict
  rollback_verifying --> manual_intervention: unhealthy restoration
  manual_intervention --> rollback_pending: new explicit recovery approval
```

Claims and retries are attempt records attached to these states, not extra logical actions. Other nonterminal phases can also require manual attention after a fixed deadline, invalid configuration or unrecoverable failure.

## Verification attempts

Each observation of a verification run is stored as an append-only attempt: its slot, collection status, outcome, whether it counted, the evaluation and the evidence it was judged on. A slot is one query-step interval counted from the start of the run. A run holds at most one attempt per slot, so a duplicate delivery, a worker takeover that collects again, or a manual refresh in the same interval cannot add to a streak. The first write wins and a later write for the same slot changes nothing.

An attempt is saved in the same transaction as the job update that accounts for it, and only by the worker that holds the current lease. It creates no action event or audit record: an observation is not a workflow transition. History is never trimmed; a job that reaches 5000 attempts is an error to escalate. The sealed verification plan cannot be replaced, added or removed after the job exists, and a run cannot move its deadline.

JSON schema 11 and PostgreSQL migration 009 add attempt storage. Both are additive: existing jobs keep working and start no run. The PostgreSQL table rejects updates and deletes.

## Retries and recovery

Provider unavailability, missing capabilities, timeouts and uncertain acknowledgements have sanitized failure codes. Retries use exponential backoff from 5 seconds, capped at 160 seconds plus deterministic jitter of less than 25%. The configured attempt cap and existing fixed action/verification deadlines both apply. Transitions reset the per-phase retry counter; attempt history remains.

An uncertain apply or rollback response is inspected on the next attempt before any mutation is retried. Confirmed applied/restored state is not dispatched again. Failed live preflight cancels an unmodified forward action; drift, changed plugin release, retry exhaustion and unrecoverable deadlines require operator attention. Policy configuration and reviewed-plan authorization beyond the foundation policy remain owned by CON-28/30.

For an unresolved job, inspect the resource and its audit history first. Restore the expected plugin release and resolve external drift. The existing `POST /api/recommendations/{id}/recover` command requires explicit approval and rechecks recovery safety; it is not an unconditional replay.

## Cancellation and shutdown

`POST /api/recommendations/{id}/cancel` atomically cancels only a prepared, unclaimed job. Repeating an already successful cancellation returns the same job. If claim wins the race, cancellation returns HTTP 409. After dispatch intent, the API never claims a provider mutation was cancelled; use governed recovery when required.

Shutdown cancels the provider context and makes a bounded attempt to finish/release the claim. If storage is unreachable or the process is killed, lease expiry enables recovery. A worker that lost ownership cannot save, renew or release its successor's work.

## Inspection

`GET /api/jobs` returns jobs plus `worker` queue diagnostics: queued work, active/expired leases, unresolved manual attention, completed jobs, total phase attempts and the oldest due time. Completion includes verified, rolled-back and cancelled outcomes; it is not a savings metric. A queue snapshot does not prove that an idle remote worker process is alive. Use the lease timestamps and process supervision together.

`GET /api/jobs/{job_id}` returns one job with its phase, correlation ID and the commands the caller may use now. Offer only commands marked `allowed`; the command routes check again, so a read that has gone stale cannot force anything. `GET /api/jobs/{job_id}/timeline` pages through the job's events (the worker's routine claims and releases are left out), and `GET /api/jobs?limit=50` pages through jobs, newest action first.

`GET /api/jobs/health` reports `idle`, `healthy`, `degraded` or `unavailable` (the store is not durable, so no change can be executed). `overdue_work` means a job is past its deadline, or due and untouched, by more than two minutes, `expired_leases` that a worker stopped mid-step, `manual_attention` and `rollback_failed` that an operator is needed.

A refused command returns a `code`, the same word the job lists as the command's reason where one applies:

| Code | Meaning |
| --- | --- |
| `job_not_found` | No such job |
| `already_dispatched` | Too late to cancel |
| `not_unresolved` | Recover and reconcile apply only to manual intervention |
| `worker_busy` | A worker holds the job |
| `job_changed` | The job changed while the command ran |
| `plugin_unavailable` | The action plugin release that made the change cannot be used |
| `external_drift` | Something else changed the resource; reconcile it |
| `policy_blocked` | Policy does not allow recovery |
| `inspection_failed` | The provider could not be read; nothing was changed |

Recover and reconcile refusals that were `400` before are now `409` with a code, and recovering a missing job is `404`.

Each job includes its dispatch identity, digest, revision, current lease, sanitized failure code and phase-attempt history. Attempts record worker identity, fencing token, phase, start, finish and outcome. Full state transitions remain correlated through the existing action and audit APIs. Detailed claim events are part of audit history; a product activity summary should not count them as separate actions.

## Upgrade safely

1. Stop all old API and worker processes. Do not roll old and new dispatchers together.
2. Back up the PostgreSQL database or JSON state file using the existing storage procedure.
3. Start the new binary. PostgreSQL migration 005 protects worker-version metadata; JSON schema 7 adds the worker protocol migration. Existing queued jobs retain their identity and state.
4. Legacy queued forward jobs without a captured plan digest fail closed before mutation. Reevaluate and explicitly approve a new recommendation. Already applied or rollback work is inspected and reconciled from its stored snapshots.
5. Confirm `/api/jobs`, storage diagnostics and audit health before starting additional workers.

Older binaries refuse the newer schema at startup. The database also rejects updates that strip an existing worker revision. These checks do not replace stopping already-running old binaries before upgrade. Restore a compatible backup for a downgrade; do not edit migration ledgers or remove lease fields by hand.

## Validation

Run the repository backend gate with the pinned Go version:

```sh
scripts/ci/backend.sh
```

Set `CI=true` for the store suite to create and clean up an isolated pinned PostgreSQL container, or supply `CONSIZE_TEST_DATABASE_URL` for a disposable test database. The suite creates per-test schemas; never point it at an application database.

```sh
CI=true go test -race ./internal/store ./internal/safety ./internal/api -count=1
CI=true go test ./internal/store -run PostgresWorker -v -count=1
```

Tests cover competing connections and subprocesses, lease expiry and stale writes, heartbeat loss, cancellation races, interrupted phases, lost apply/rollback acknowledgements, immutable intent, audit transaction failure, schema upgrades, API contracts and bounded contention soak. Live provider qualification remains separate from deterministic store/controller tests and must be recorded against the exact release commit.

## Verification run lifecycle

When the verification window opens the worker creates a run from the sealed plan and fixes its deadline. The job is then claimed every few seconds so drift and readiness checks keep their cadence, but metrics are read at most once per query step after warm-up. Each observation is recorded atomically with the job through the fenced lease, one per `(job, run attempt, slot)`, so a restart, a lease takeover or a duplicate claim cannot count a slot twice.

- A restart resumes the stored run and never restarts its clock.
- A crash between the run concluding and the job transition is repaired on the next claim.
- Leaving `verifying` for any other state cancels an open run.
- A failed run, or an expired run with a rollback policy, requests rollback once.
- An expired run without a rollback policy, a changed plan, or a full attempt history sends the job to manual intervention.
- Failed collections store fixed, provider-free reasons. Provider error text is never persisted.
