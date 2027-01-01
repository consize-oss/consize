# Policy

Policy decides whether a proposed change may proceed and on which path. Evaluation is deterministic, provider-neutral and calls no external service.

## Configure

Point the bootstrap configuration at a policy file:

```json
{ "policy": { "path": "/etc/consize/policy.json" } }
```

Without `policy.path`, Consize uses the built-in policy described below. With it, an unreadable or invalid file stops startup; Consize never falls back to the built-in policy.

## Schema version 1

The file is one JSON object of at most 1 MiB. Unknown, repeated or differently capitalised fields and `null` values are rejected.

| Field | Required | Description |
|---|---|---|
| `schema_version` | yes | `1` |
| `policies` | yes | 1 to 256 policy objects |
| `policies[].id` | yes | Unique, lowercase letters, digits, `.`, `_`, `-`; up to 64 characters |
| `policies[].version` | yes | `MAJOR.MINOR.PATCH` |
| `policies[].enabled` | yes | Disabled policies are recorded as skipped |
| `policies[].effect` | yes | `allow`, `deny`, `require_review`, `constrain`, `require_verification` |
| `policies[].selectors` | no | Which requests the policy applies to; omitted means all |
| `policies[].constraints` | with `constrain` | Limits on the change |
| `policies[].description`, `metadata` | no | Operator notes |

### Selectors

Different selector fields must all match. Values within one field are alternatives.

On effects other than `allow`, text values are compared without regard to case. Label keys and values are always exact. On load and reload, `serve` and `worker` log a warning for each provider, resource type or owner value that no built-in name or registered resource uses; the file still loads, because a rule may be written before discovery. One policy may be at most 24 KiB.

`resource_types`, `providers`, `environments` (`production`, `staging`, `development`), `owners`, `criticalities` (`low`, `medium`, `high`), `labels` (exact key and value, all required), `risk` and `confidence` (`low`, `medium`, `high`), `recommendation_types`, `action_modes` (`dry_run`, `approved`, `auto`).

### Constraints

| Constraint | Meaning |
|---|---|
| `max_reduction_ratio` | Largest allowed `(current - proposed) / current`, checked for both request and limit in `parameters.patch` |
| `min_confidence` | Lowest accepted recommendation confidence |
| `allowed_action_modes` | Modes that may be used |

A constraint that cannot be checked denies the request. The reduction limit reads `parameters.patch` with exact key names and whole numbers, and cannot assess a change that adds or removes a limit. The action plugin must declare the `action.parameter_patch` capability, promising that it changes quantities exactly as `parameters.patch` describes; a plugin without it is denied under a reduction limit. The built-in Kubernetes plugin declares it.

A workload-wide Kubernetes patch is spread across containers in proportion, rounding each cut down, so no container loses a larger share than the workload. The total can stay slightly above the requested value, by less than one millicore or byte per container.

## Precedence

Every matching policy applies, so file order has no effect.

1. Any `deny` denies.
2. At least one `allow` must match. Other effects never grant permission.
3. Constraints combine to the strictest values: the smallest reduction, the highest confidence, and the intersection of modes.
4. A violated constraint denies.
5. Otherwise `require_review` yields review required, constraints yield allowed with constraints, and the rest is allowed.

A file in which enabled `allow` and `deny` policies have identical selectors is rejected.

### Unknown metadata

- An unknown value (environment, owner, criticality, risk, confidence) never matches a selector on an `allow` policy, and always matches it on any other effect.
- An unknown environment or owner denies `approved` and `auto` requests. Explicit approval cannot override this. Dry runs are still permitted.
- A missing label is treated as absent, not unknown.

## Decisions

| Outcome | `dry_run` | `approved` | `auto` |
|---|---|---|---|
| allowed, allowed with constraints | `recommend_only` | `approved` | `approval_required` |
| review required | `recommend_only` | `approved` | `approval_required` |
| denied | `blocked` | `blocked` | `blocked` |

Explicit approval satisfies a review requirement. Each decision records the outcome, reason codes and explanations, matched and skipped policies, effective constraints, the input snapshot and its digest, the configuration digest, the evaluator version and the evaluation time. It is stored with the action and job, and in the `policy` audit family. The load and reload audit events hold the rules behind each configuration digest, split into numbered parts when a rule set is large.

Before an approved change is applied, Consize evaluates again. If the policy file, the evaluator or any policy input has changed since approval, the job is cancelled with the reason, and a new recommendation is needed. Recovery of a previously applied change is stopped only by a matching `deny`, evaluated against the resource as it is now; rules selecting on risk, confidence or recommendation type are ignored if the recommendation has no such value. Automatic rollback already authorized at approval is not re-evaluated.

`require_verification` marks the decision. Direct apply already requires metrics verification.

## Built-in policy

`oss-foundation-v1` applies when no file is configured. It permits explicitly approved changes for resources with a known environment and owner, never applies automatically, and records why review is needed (production, high criticality, or a mutating plugin).

## Example

[`examples/policy/policy.json`](https://github.com/consize-oss/consize/blob/main/examples/policy/policy.json) allows known environments, holds production to a 30% reduction with high confidence and verification, holds staging and development to 50% with medium confidence, and freezes workloads labelled `change-freeze: "true"`.

## Reload and troubleshooting

Send `SIGHUP` to the running `serve` or `worker` process. The new file is validated first. If it is invalid, the previous policy stays active, the error is logged, and a `policy.reload.failed` audit event is recorded. Reload each process that reads the file: if `serve` and `worker` hold different versions, approved jobs are cancelled. Send `SIGHUP` only when `policy.path` is set; otherwise the signal stops the process.

| Reason code | Meaning |
|---|---|
| `no_matching_allow` | No enabled `allow` policy matched |
| `denied_by_policy` | A `deny` policy matched; the explanation names it |
| `environment_unknown`, `owner_unknown` | Fix the resource metadata |
| `reduction_exceeds_maximum`, `confidence_below_minimum`, `mode_not_allowed` | A constraint was violated |
| `change_unavailable` | The change could not be read to check a reduction limit |

## Limits

There is no policy editor, remote policy service or expression language. Policy rules are not role-based, and there is no multi-person approval.
