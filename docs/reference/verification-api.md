# Verification API

Read the state of verification and rollback, and the counts built from it. Every route needs the `read` permission and answers with `Cache-Control: no-store`. The schema of each response is in `openapi/openapi.yaml`. Example responses for every phase are in `ui/lib/fixtures/verification.ts`. The rules themselves are described in the [verification model](verification.md).

| Route | Returns |
|---|---|
| `GET /api/verifications` | One row per job, most recently submitted first. Filters: `active`, `resource_id`. |
| `GET /api/verifications/{job_id}` | Rules, baseline, schedule, latest checks, rollback decision, restoration and commands. |
| `GET /api/verifications/{job_id}/attempts` | Every observation, oldest first, with its checks. Raw evidence is not returned. |
| `GET /api/verifications/outcomes` | Counts of completed changes. Filters: `resource_id`, `environment`, `account`, `since`, `until`. |
| `GET /api/verifications/health` | State of the verifier and its backlog. |

Lists take `limit` (1 to 200, default 50) and `cursor`. Pass `next_cursor` back while `has_more` is true. Unknown or repeated parameters are refused with 400.

## Phases

`phase` is what a screen should show. Do not work it out from the job state.

| Phase | Meaning | Ends on its own |
|---|---|---|
| `queued` | Accepted, nothing sent to the provider. | Yes |
| `applying` | The change is being applied. | Yes |
| `waiting_for_rollout` | Waiting for the workload to be ready. | Yes |
| `warm_up` | Waiting before evidence counts. This includes the isolation period, at least 30 minutes, that keeps pre-change samples out. | Yes |
| `scheduled` | The window is open and nothing has been observed. | Yes |
| `collecting` | The latest observation did not count. | Yes |
| `passing_so_far`, `warning_so_far`, `failing_so_far` | The latest counted observation. Not a result. | Yes |
| `inconclusive` | The latest counted observation had missing or unusable evidence. | Yes |
| `operationally_verified` | Accepted. It can include an advisory warning, see `checks`. | Final |
| `rollback_requested`, `rolling_back`, `verifying_restoration` | Restoring the captured state. | Yes |
| `restored` | The captured state is back and passed its check. | Final |
| `warning` | Advisory checks did not pass and the warning policy asks for review. | Operator |
| `failed` | The run concluded as failed and no rollback was started. The change is still in place. | Operator |
| `restored_unhealthy` | The captured state is back and failed its check. | Operator |
| `rollback_failed` | A rollback, automatic or started with `recover`, did not finish. | Operator |
| `manual_attention` | The worker stopped without a concluded run, for example when readiness was lost and rollback is manual. `summary` says why. | Operator |
| `canceled` | Canceled before anything was sent. | Final |

Poll again after `poll_after_seconds`. Zero means nothing changes until an operator acts, or ever.

## Checks

`checks_from` says which evaluation `checks` belong to: the run's `conclusion`, the `latest_attempt`, the `last_failure`, the `result` of a job without a plan, or `none`. Each check carries the baseline value, the observed value, its unit, its limits and a reason. A missing value is absent, never zero. After a rollback, `checks` still describes the applied change and `restoration` describes the restored one.

Durations inside `rules.schedule` are nanoseconds. `schedule` gives the times of the current run. In `verifying_restoration` it gives the restoration window instead. `next_check` is the earliest time another observation can count.

`has_plan` is false for jobs created before verification plans. They have no rules, baseline or attempts. `plan_intact` false means the stored plan no longer matches its digest.

## Commands

`commands` lists the operations for this job. Send only a command with `allowed: true`, with its `body` if it has one. `recover` needs `{"mode":"approved"}`. The command can still be refused: the job may have moved, the resource may have drifted, or policy may block recovery. Those are checked when the command runs.

All three need the `changes.recover` permission, which operators and administrators hold.

| Command | Allowed when |
|---|---|
| `cancel` | Nothing has been sent to the provider. |
| `reconcile` | The job is unresolved. |
| `recover` | The job is unresolved. |

`reason` is `permission_denied`, `already_dispatched`, `already_cancelled`, `not_unresolved`, `plugin_unavailable` or `worker_busy`.

There is no manual refresh. A run counts at most one observation per query step, so an extra read could not bring a result forward. There is also no cancel once a change is applied: stopping verification would leave an unchecked change in place.

## Typed problems

Problems with a run are data in a successful response, not HTTP errors.

| Problem | Where it shows |
|---|---|
| Missing or rejected baseline | The change is refused when submitted, with a reason such as `required_signal_unusable`. |
| Stale evidence or a changed resource before dispatch | `phase` `canceled`, explained in `summary`. |
| Drift after dispatch | `phase` `manual_attention`, explained in `summary`. |
| Metrics unavailable | Attempt `collection` and check status `unavailable`; health problem `metrics_unavailable`. |
| Expired window | `rollback_decision.trigger` `verification_timeout`, or `manual_attention`. |
| Insufficient evidence | Check status `inconclusive` or `unavailable`. |
| Conflicting command | 409 from the command route. |

## Counts

`outcomes` and the dashboard `stats` use the same rules. Each job is counted once, however many events it produced.

| Field | Counts jobs that |
|---|---|
| `verified_changes` | were accepted and passed every check. |
| `warning_changes` | were accepted despite an advisory warning. |
| `rolled_back_changes` | applied a change and had the captured state restored, healthy or not, including a restoration held for review. |
| `rollback_failed_changes` | started a rollback that did not finish. |
| `unresolved_changes` | applied a change and stopped for an operator, for example a failed run with manual rollback. |
| `completed_changes` | are the sum of the five above. |
| `rollback_rate` | `rolled_back_changes / completed_changes`, in percent. Zero when nothing completed. |

Jobs still running and jobs that never changed the resource are left out. `since` is inclusive and `until` exclusive, and both apply to the time the worker last moved the job. Reading an unresolved job with `reconcile` does not move it.

These are operational counts. They say nothing about billing. Money figures on the dashboard are estimates kept separately.

## Health

| `status` | Meaning |
|---|---|
| `idle` | Nothing pending and no problem. |
| `healthy` | Work pending and no problem. |
| `degraded` | `overdue_work`, `rollback_failed`, `unhealthy_changes` or `metrics_degraded`. |
| `unavailable` | The metrics plugin cannot be used. |
| `disabled` | Verification is turned off. Earlier jobs still finish and their problems stay listed. |

`unhealthy_changes` means a job is `failed` or `restored_unhealthy`. Other jobs waiting for an operator, such as a warning held for review, are counted in `manual_attention` without degrading the status. There is no command that only acknowledges a job, so a problem stays until the job leaves that state.

`pending` is the queue depth. A job is overdue two minutes after its deadline, or when it has been due and untouched for two minutes. That is how a stalled worker shows. `failure_rate` and `inconclusive_rate` are percentages of `runs_ended`; canceled runs are left out.

Alert on `status` being `unavailable`, on `overdue` above zero and on `rollback_failed` above zero.

## Walkthroughs

A change that passes:

1. `GET /api/verifications?active=true` lists the job as `queued`, then `applying` and `waiting_for_rollout`.
2. `GET /api/verifications/{job_id}` shows `warm_up` until `schedule.warm_up_ends`, then `scheduled` and `passing_so_far`.
3. Once the window has passed with enough consecutive passes, `phase` is `operationally_verified`, `poll_after_seconds` is 0 and `verified_changes` goes up by one.

A change that fails with rollback on failure enabled:

1. `phase` reaches `rollback_requested`, with `rollback_decision.trigger` and the failing check in `checks`.
2. It moves through `rolling_back` and `verifying_restoration`. Restoration has its own window.
3. `phase` is `restored`, `restoration.status` reports the restored workload, and `rolled_back_changes` goes up by one. `verified_changes` does not.

## Troubleshooting

- **Stays in `warm_up`.** Expected for at least 30 minutes after rollout. See `schedule.warm_up_ends`.
- **Stays in `collecting` or `inconclusive`.** Read the latest attempt. The check's reason names the signal that is missing.
- **`overdue` is true.** Check that a worker is running and can reach the store.
- **`rollback_failed`.** Read `summary`, inspect the workload, then use `reconcile` or `recover`.

## Limitations

- Health covers this server's view of the store and plugin. It is not a liveness probe of remote workers.
- The list, counts and health read every stored job on each request. Detail and attempts read one.
- `verified_savings_monthly` on the dashboard is not changed by this API.
