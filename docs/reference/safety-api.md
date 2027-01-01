# Policy and preflight API

What a client needs to show whether a change is allowed and safe to attempt,
without working it out itself. The schemas are in `openapi/openapi.yaml`.

## Endpoints

| Method and path | Permission | Purpose |
|---|---|---|
| `GET /api/policies`, `GET /api/policies/{id}` | `read` | Active policy set and enforcement health |
| `POST /api/policies/validate` | `policies.manage` | Check a policy document without activating it |
| `POST /api/policies/reload` | `policies.manage` | Re-read the configured policy file |
| `GET /api/recommendations/{id}/safety` | `read` | Policy and preflight state per action mode |
| `POST /api/recommendations/{id}/evaluate` | `recommendations.review` | The same, recording the evaluations |
| `POST /api/recommendations/{id}/preflight` | `recommendations.review` | Start a preflight |
| `GET /api/recommendations/{id}/preflights` | `read` | Preflight history, newest first |
| `GET /api/preflights/{id}` | `read` | One operation and its report |
| `POST /api/preflights/{id}/cancel` | `recommendations.review` | Cancel a running preflight |

None of these changes infrastructure. See [Roles and permissions](access.md) for
who holds each permission.

## Operator policy guide

1. Read what is enforced: `GET /api/policies`. `source` is `builtin` or `file`.
2. Validate a change before installing it: send the document as the body of
   `POST /api/policies/validate`. `warnings` names selectors that match nothing
   in the current inventory.
3. Put the file at the configured `policy.path`, then call
   `POST /api/policies/reload`. A rejected file returns `422` and the previous
   set stays active.

The API never accepts a policy to activate, only the server-side file. Reload
affects the process that answers. A separate worker, or other replicas, must be
reloaded with `SIGHUP`; until then they may decide differently, and the worker's
decision is the one that governs a change. See [Policy](policy.md) for the
document format.

## Preflight

```http
POST /api/recommendations/1/preflight
{"mode": "approved", "expected_revision": "<revision from the safety view>"}
```

The answer is `202` with an operation. Poll `GET /api/preflights/{id}` until
`status` is not `running`. Only `completed` carries a report; `failed`,
`cancelled` and `interrupted` prove nothing about the workload.

A repeat of the same request while one is running returns that operation. A
process runs at most four at a time and answers `429` beyond that. A run is
limited to one minute. Operations are stored in the audit history, so they are
readable after a restart and by other replicas. One that was running when its
process stopped reads as `interrupted` once that minute has passed.

`available: true` means nothing already known would refuse the change. Execution
still collects a baseline and runs its checks, and can refuse on either.

Execution also needs an accepted recommendation, reported as `review_required`.
See [Review](recommendation-lifecycle.md#review). A preflight does not need it.

**A report never authorizes execution.** `execute` and the worker run their own
checks, whatever a client has seen.

## Execution authorization

Executing an accepted recommendation writes an `authorization` onto the job. It
records the requester and the reviewer separately and names the resource state,
plan, dispatch identity, preflight report and plugin release that were checked.

It expires two minutes after the baseline was read, or when the recommendation
does, whichever is first. Immediately before applying, the worker requires that
it has not expired and that the accepted review, resource, plan and plugin
release are unchanged. It then marks it consumed and calls the plugin. The job
store refuses to add, change, remove or reset an authorization.

```mermaid
sequenceDiagram
    participant R as Reviewer
    participant Q as Requester
    participant C as Safety controller
    participant S as Job store
    participant P as Plugin
    R->>C: accept recommendation
    Q->>C: execute
    C->>P: preflight
    C->>S: create job with authorization
    C->>C: worker rechecks expiry and bindings
    alt still valid
        C->>S: mark consumed
        C->>P: apply
    else expired or changed
        C->>S: cancel, nothing applied
    end
```

A retry of the same dispatch, including after a restart, reuses the
authorization while it is still valid. Otherwise the job is cancelled with no
change made: accept and execute a new recommendation. A job queued by an earlier
version has no authorization and is cancelled the same way.

Requiring the reviewer to be a different person from the requester is not
enforced yet. Rollback and recovery have their own checks and do not use this
authorization.

## UI state contract

Show only the modes and states the safety view returns. `available: false` means
the action must not be offered; `reason_codes` and `next_steps` say why. A
preflight may still be requested when the only reasons are `resource_busy`,
`metrics_unavailable`, `verification_unsupported` or `plugin_blocked`, which
block execution but not the checks.

| Policy state | Meaning |
|---|---|
| not evaluated | No response yet (client side) |
| evaluating | Request in flight (client side) |
| `allowed` | Nothing restricts the change. Approval may still be required |
| `constrained` | Allowed within `effective_constraints` |
| `review_required` | A person must weigh the listed reasons |
| `denied` | Policy refuses it |

| Preflight state | Meaning |
|---|---|
| `not_run` | No preflight for this mode |
| `running` | Wait and poll |
| `passed` | Mandatory checks passed |
| `warning` | Passed, with advisory checks that did not |
| `blocked` | A mandatory check did not pass |
| `expired` | Past `expires_at`; run again |
| `stale` | Something changed since; see `stale_reasons` |
| `failed` | The checks did not complete; see the operation's `reason_code` |
| `unavailable` | The plugin or store cannot provide preflight |

`stale_reasons` are `policy_changed`, `inputs_changed`, `plugin_changed` and
`resource_changed`. Resource changes are judged from the inventory, so run
discovery to see changes made directly in the cluster.

Example responses for these states are in `ui/lib/fixtures/safety.ts`,
generated from the server's types.

## Troubleshooting

| Code | What to do |
|---|---|
| `revision_conflict` | Reload the safety view and review it again |
| `stale_resource` | Run discovery and generate a new recommendation |
| `policy_denied`, `policy_recommend_only` | Read `decision.reasons` |
| `unsupported_mode` | Use `dry_run` or `approved` |
| `preflight_unsupported`, `action_plugin_unavailable` | Check `health.action_plugins` |
| `verification_disabled`, `worker_unavailable` | Enable verification; use a durable store |
| `resource_busy` | Finish or reconcile the other action on this resource |
| `verification_unsupported`, `metrics_unavailable` | Fix the verification or metrics configuration |
| `plugin_blocked` | The action or metrics plugin is disabled or revoked |
| `preflight_busy` | Retry after `Retry-After` |
| `preflight_not_running` | It has finished, or another process runs it |
| `plan_rejected` (operation) | The live workload no longer matches the recommendation, or the change exceeds what the plugin will plan |
| `preflight_timeout`, `preflight_failed` (operation) | Check cluster access, then retry |
| `403` | The token's role is too low for the endpoint |

To trace one run, query `GET /api/audit?workflow_id={preflight id}`. Events are
`preflight.requested`, `started`, `passed` or `blocked`, `cancel_requested` and
`operation.failed` or `operation.cancelled`.

## Limitations

- One policy set is active at a time; there is no editor or remote distribution.
- Requester and approver are not yet separated. That belongs to the
  authorization work.
- Cancellation works only in the process running the operation.
- Beyond 10,000 preflight events for one recommendation, only recent history is
  returned and the list says `truncated`.
- The scenario tests use a fake cluster. See
  [Kubernetes preflight](preflight.md#testing-against-a-cluster) for the plugin's
  real-cluster test.
