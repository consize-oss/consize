# Verification model

Verification checks whether a workload is still operating safely after an applied change. It is an **operational** check. It never reports realized or estimated financial savings, and none of its output refers to cost.

The model is versioned (`consize.verification/v1`) and the rule set is versioned separately (`consize.verification.rules/v1`).

## Lifecycle

A verification has three parts.

| Part | What it is |
|---|---|
| Baseline | Evidence taken before the change, qualified and recorded with the plan. |
| Plan | A sealed record of the action, recommendation, resource, before and after state, policy decision, metrics plugin, query versions, rule set and baseline. It carries a digest. Changing any bound input makes `Verify` fail. |
| Run | One attempt against a plan. A run owns warm-up, minimum window, consecutive-result counting and the deadline. |

Plan states: `ready`, `active`, `completed`, `canceled`, `expired`.
Run states: `pending`, `collecting`, `concluded`, `canceled`, `expired`.

Outcomes: `pending`, `collecting`, `passed`, `warning`, `failed`, `inconclusive`, `unavailable`, `canceled`, `expired`, `rolled_back`.

## Baselines

A baseline is accepted only when all of these hold. Otherwise the change is not submitted.

- Resource and metrics plugin match the action (`identity_mismatch`).
- The collection time is not in the future and not older than the maximum baseline age, 1 hour by default (`chronology_invalid`, `baseline_stale`).
- Every required signal is present, numeric, finite and not negative (`required_signal_unusable`).
- Evidence quality is not blocked (`evidence_quality_blocked`).
- The resource version has not changed since the baseline was taken (`resource_changed`).
- Every record maps to the one resource (`mapping_ambiguous`).

The baseline stores values, units, coverage, replica count, container names and the resource version. `CompareBaselines` reports drift between two baselines. A change above the tolerance (20% by default) or any change in replicas, containers or resource version invalidates the recommendation.

## Checks

| Check | Default limit | Severity |
|---|---|---|
| `evidence_quality` | Evidence must be fresh, complete, correctly attributed and in matching units. | Always mandatory |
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
- **Warning** means only advisory checks did not pass. `warning_policy` decides whether a warning completes the verification (`complete`) or asks for review (`review`, the default).
- **Evidence quality gating.** Problems with identity, time order, units or record mapping block every metric check. Quality problems on one signal block only the checks that use that signal. A quality problem on a signal used only by advisory checks does not block.

## Timing

- **Warm-up.** Results during warm-up are recorded and not counted.
- **Query step.** Results closer together than the step are not counted.
- **Minimum window.** A passing run concludes only after the window has elapsed and the required consecutive passes are reached.
- **Failure.** The run concludes as soon as the required consecutive failures are reached (1 by default).
- **Gaps.** An inconclusive or unavailable result resets both streaks.
- **Deadline.** The run expires at the deadline. Late evidence does not rescue an expired run.

## Rollback eligibility

The result carries a rollback assessment: `eligible`, a `trigger` and a reason. A failed run is eligible when `rollback_on_failure` is set. An expired run is eligible when `rollback_on_timeout` is set. Verification only reports this. It does not change any provider. Rollback execution belongs to the safety controller.

## Policy

Policy can require stricter rules (`Requirements`). It can lower limits, lengthen the minimum window, raise consecutive counts and make checks mandatory. It cannot relax local configuration.

## Validation

Configuration is rejected rather than corrected. Examples: a ratio below 1 or above the bound, NaN or infinite values, negative limits, an unknown warning policy or advisory check, every check advisory, a query step longer than the window, and a deadline that cannot fit the required passes.

## Current limits

- The controller creates and stores the plan with each job. Persisting `Run` records in the durable verification worker is tracked in CON-35.
- The availability rule is implemented and tested, but is disabled in the controller until a provider supplies a workload observation. The worker gates on provider readiness today. Rollback integration is tracked in CON-38.
- Verification compares p95 and max statistics. It does not evaluate application-level service objectives unless you configure signal checks for them.
