# Verification model

Verification checks whether a workload is still operating safely after an applied change. It is an **operational** check. It never reports realized or estimated financial savings, and none of its output refers to cost.

The model is versioned (`consize.verification/v1`) and the rule set is versioned separately (`consize.verification.rules/v1`).

## Lifecycle

A verification has three parts.

| Part | What it is |
|---|---|
| Baseline | Evidence taken before the change, qualified and recorded with the plan. |
| Plan | A sealed record of the action, recommendation, resource, before and after state, policy decision, metrics plugin, query versions, rule set and baseline. It carries a digest, and `Verify` also re-validates the rules. The digest is an unkeyed hash: it detects accidental or partial edits, not someone who can rewrite the stored plan and recompute it. The worker verifies the plan before every evaluation and refuses to proceed if it fails. |
| Run | One attempt against a plan. A run owns warm-up, minimum window, consecutive-result counting and the deadline. |

Plan states: `ready`, `active`, `completed`, `canceled`, `expired`.
Run states: `pending`, `collecting`, `concluded`, `canceled`, `expired`.

Outcomes: `pending`, `collecting`, `passed`, `warning`, `failed`, `inconclusive`, `unavailable`, `canceled`, `expired`, `rolled_back`.

## Baselines

A baseline is accepted only when all of these hold. Otherwise the change is not submitted.

- Resource and metrics plugin match the action (`identity_mismatch`).
- The resource version has not changed between loading the recommendation and reading the baseline. Resources that do not record a version skip this check.
- The collection time is not in the future and not older than the maximum baseline age, 1 hour by default (`chronology_invalid`, `baseline_stale`).
- Every required signal is present, numeric, finite and not negative (`required_signal_unusable`).
- Evidence quality is not blocked (`evidence_quality_blocked`).
- The resource version has not changed since the baseline was taken (`resource_changed`).
- Every record maps to the one resource (`mapping_ambiguous`).

The baseline stores values, units, coverage, replica count, container names and the resource version. `CompareBaselines` reports drift between two baselines. A change above the tolerance (20% by default) or any change in replicas, containers or resource version invalidates the recommendation.

## Checks

| Check | Default limit | Severity |
|---|---|---|
| `evidence_quality` | Evidence must be fresh, complete, correctly attributed, in matching units and collected with the same queries the plan was sealed with. | Always mandatory |
| `memory_p95` | At most 1.25 times the baseline, plus an optional absolute increase in bytes. | Mandatory |
| `cpu_p95` | At most 1.5 times the baseline, plus an optional absolute increase in cores. | Mandatory |
| `restarts` | No more than the configured increase (0 by default). Compared with the limit, not the baseline. | Mandatory |
| `availability` | Ready replicas at least the minimum ratio and the rollout settled. Needs a provider observation. | Mandatory when enabled |
| configured signal checks | The `checks` list, one rule per signal. | Mandatory |

List a check in `advisory_checks` to make it advisory. An advisory check that fails, is missing or is inconclusive produces `warn` and never blocks. At least one mandatory check must remain, and evidence quality cannot be made advisory.

## Reading results

Each check has a status: `pass`, `fail`, `warn`, `inconclusive` or `unavailable`. The overall outcome uses this precedence: `failed`, then `unavailable`, then `inconclusive`, then `warning`, then `passed`.

- **Missing evidence** is `unavailable`. It is never a pass and never zero.
- **Unusable evidence** (not a number, infinite, negative or the wrong type) is `inconclusive`.
- **Failed** means a mandatory limit was exceeded by usable evidence. A failure outranks missing evidence on other checks.
- **Warning** means only advisory checks did not pass. `warning_policy` decides what happens. With `complete`, the job is marked verified. With `review` (the default), the worker stops the job in `manual_intervention` with the advisory results attached, and does not mark it verified or roll it back.
- **Evidence quality gating.** Problems with identity, time order, units or record mapping block every metric check. Quality problems on one signal block only the checks that use that signal. A quality problem on a signal used only by advisory checks does not block.

## Timing

- **Warm-up.** Results during warm-up are recorded and not counted.
- **Query step.** Results closer together than the step are not counted.
- **Minimum window.** A passing run concludes only after the window has elapsed and the required consecutive passes are reached.
- **Failure.** The run concludes as soon as the required consecutive failures are reached (1 by default).
- **Gaps.** An inconclusive or unavailable result resets the pass streak. It keeps the failure streak, so failures separated by gaps still conclude as failed.
- **Timing uses the evaluation.** An evaluation must be made within one query step of the clock, only counts if its evidence began after warm-up, and must be at least one query step after the previous counted result. Replaying an evaluation adds nothing.
- **Deadline.** The run expires at the deadline. Late evidence does not rescue an expired run.

## Rollback eligibility

The result carries a rollback assessment: `eligible`, a `trigger` and a reason. A failed run is eligible when `rollback_on_failure` is set. An expired run is eligible when `rollback_on_timeout` is set. Verification only reports this. It does not change any provider. Rollback execution belongs to the safety controller.

## Policy

Policy can require stricter rules (`Requirements`). It can lower limits, lengthen the minimum window, raise consecutive counts and make checks mandatory. It cannot relax local configuration.

## Validation

Configuration is rejected rather than corrected. Examples: a ratio below 1 or above the bound, NaN or infinite values, negative limits, an unknown warning policy or advisory check, every check advisory, a query step longer than the window, and a deadline that cannot fit the required passes.

## Current limits

- The worker runs the sealed plan as a durable verification run. It applies `warm_up`, `query_step`, `consecutive_pass` and `consecutive_fail`: it observes once per query step after warm-up, records each observation, and decides on consecutive results. The run's deadline is fixed when the window opens and retries never move it. Jobs created before plans existed, and rollback verification, still use a single evaluation.
- The controller creates and stores the plan with each job. Persisting `Run` records is tracked in CON-35.
- Jobs created before plans existed keep the previous single-evaluation path.
- The availability rule is implemented and tested, but is disabled in the controller until a provider supplies a workload observation. The worker gates on provider readiness today. Rollback integration is tracked in CON-38.
- Verification compares p95 and max statistics. It does not evaluate application-level service objectives unless you configure signal checks for them.

## Collection outcomes

Each observation records how the evidence was collected. Anything other than `valid` is never a pass.

| Collection | Meaning | Outcome |
| --- | --- | --- |
| `valid` | All required signals present, inside the window | Evaluated by the rules |
| `plugin_unavailable` | No usable metrics plugin | `unavailable` |
| `query_failed` | The metrics read failed | `unavailable` |
| `missing_series` | A required signal is absent | `unavailable` |
| `partial` | Coverage reaches outside the window | `inconclusive` |
| `stale` | Evidence was collected too long ago | `inconclusive` |

If the deadline passes without enough consecutive passes, the run expires. With a rollback policy the worker requests rollback once. Without one the job goes to manual intervention.

## Rollback record and outcomes

The first time an applied change is judged to have failed, the job stores
`rollback_decision`: whether to roll back (`automatic` or `manual`), what
triggered it and why. It cannot be changed, so retries and restarts do not create
another request. `verification_result` keeps the check of the applied change and
`rollback_result` holds the check of the restored workload.

| `outcome` | Meaning |
| --- | --- |
| `operationally_verified` | The change passed its health checks. |
| `rolled_back` | The original state was restored and passed its checks. |
| `restored_unhealthy` | The original state was restored but checks still fail. |
| `rollback_failed` | Restoration did not complete. Reconcile, then recover. |
| `manual_attention` | An operator must decide. No automatic rollback was authorized. |
| `canceled` | Nothing was changed. |

No outcome means that savings appeared on a bill.
