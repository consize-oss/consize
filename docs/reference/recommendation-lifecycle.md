# Recommendation lifecycle, risk and priority

A recommendation is a proposal. It is not a change. Approval, execution and
verification are separate steps with their own records.

## Lifecycle

```text
pending ──> planned ──> approved ──> executing ──> verified
   │           │           │             ├──────> failed
   │           │           │             ├──────> rolled_back
   │           │           │             └──────> manual_intervention
   └───────────┴───────────┴──> rejected | expired | superseded
```

The exact accepted transitions are in
[Recommendation and Action Contracts](../engineering/recommendation-action-contracts.md#allowed-transitions).
Every status change writes a `recommendation.*` audit event in the same
transaction. The actor is the signed-in caller, the job's requester, or
`consize` for automatic changes.

A check that produces no proposal because it is unsafe or lacks evidence writes
`recommendation.blocked`. A result of "no change needed" writes nothing.

## Review

Approved execution needs an accepted recommendation. The API answers `409` with
`review_required` until then. A dry-run plan and preflight do not need it.

Accepting records one operator's review. It is not a second-person approval, it
changes nothing in the cluster, and the status stays `pending` or `planned`.
`approved` means a job exists. Policy, preflight and evidence checks run again at
execution.

| Route | Role | Use |
| --- | --- | --- |
| `GET /api/recommendations/{id}` | viewer | Evidence, policy, `revision` and the operations offered now. |
| `POST /api/recommendations/{id}/accept` | operator | Body: `expected_revision`, optional `note`. |
| `POST /api/recommendations/{id}/reject` | operator | Body: `expected_revision`, `reason`, optional `note`. |
| `POST /api/recommendations/{id}/regenerate` | operator | Starts an evaluation run for the resource. |

Read the recommendation first and send its `revision` back:

```bash
curl -s -H "Authorization: Bearer $TOKEN" "$CONSIZE_URL/api/recommendations/1"
curl -s -H "Authorization: Bearer $TOKEN" "$CONSIZE_URL/api/recommendations/1/accept" \
  -d '{"expected_revision":"<revision from the read>"}'
```

A rejection reason is one of `not_needed`, `too_risky`, `incorrect_data`,
`handled_elsewhere` or `other`. The note holds up to 1000 characters and must not
contain secrets. The actor is the signed-in caller. When sign-in is not required,
every review is recorded under the local operator identity.

Accept reads current metrics before it stores anything, so the metrics provider
must be reachable. It refuses when the resource changed, the proposal expired,
confidence is low, policy blocks the change, or current usage needs more than
10% above the proposed request. Repeating the same decision returns it without a
new audit event. Two different decisions cannot both succeed.

`consize execute` records the review under its `--actor` before it submits the
job, because running the command is the decision.

A new proposal starts unreviewed. If it supersedes or replaces an accepted one,
accept it again.

## Evaluation runs

A run checks resources for recommendations in the background. It changes no
infrastructure.

```bash
# every eligible resource
curl -s -X POST -H "Authorization: Bearer $TOKEN" "$CONSIZE_URL/api/evaluation-runs"
# named resources
curl -s -H "Authorization: Bearer $TOKEN" "$CONSIZE_URL/api/evaluation-runs" \
  -d '{"resource_ids":["<resource id>"]}'
curl -s -H "Authorization: Bearer $TOKEN" "$CONSIZE_URL/api/evaluation-runs/<run id>"
```

Starting a run needs the operator role and returns `202`. While a run with the
same scope is active, another request returns `409` with its `run_id`.

| Outcome | Meaning |
| --- | --- |
| `recommended` | A new proposal was stored. |
| `unchanged` | The live proposal already says the same thing. |
| `no_change` | Nothing to change. |
| `blocked` | A change was withheld, or the resource is not supported. See `codes`. |
| `insufficient_evidence` | The metrics did not qualify. |
| `failed` | The check could not complete. See `codes`. |

A run is `succeeded` when no resource failed, `partial` when some did and
`failed` when all did. Runs are stored, and one interrupted by a restart resumes
where it stopped, up to five attempts. To run them on a schedule, see
[Configuration](configuration.md#scheduled-evaluation).

## Expiry

A proposal expires 24 hours after it is created. Set
`recommender.recommendation_ttl` to any duration from `1m` to `720h` to change
this. A recommending algorithm may set an earlier expiry.

The API worker checks once a minute and expires `pending` and `planned`
proposals:

| Reason | Meaning |
| --- | --- |
| `expired_age` | The proposal is older than its lifetime. |
| `resource_changed` | The resource no longer matches what the proposal was computed from. |
| `resource_deleted` | The resource was deleted. |
| `binding_invalid` | The stored input binding cannot be read. |

Proposals stored before expiry was recorded age from their creation time. The
first check after an upgrade can expire many of them at once.

An `approved` proposal is not expired by this check. Its job rechecks the
resource before changing anything.

## Duplicates

One resource, algorithm and target has at most one active proposal. Repeating a
check with the same inputs returns the existing record. New inputs supersede it.
Proposals that do not name a target are never merged.

Generation and evaluation runs also keep a live proposal when newer evidence
leads to the same current values, proposed change, confidence and risk, so its
review stands until it expires. It shows the evidence it was created from.

## Actionability

The list computes this for each read. It is not a stored status.

| State | Meaning |
| --- | --- |
| `actionable` | `pending` or `planned`, and nothing below blocks it. |
| `in_progress` | `approved` or `executing`. |
| `blocked` | Cannot be approved now. See `reasons`. |
| `closed` | Finished, rejected, expired or superseded. |

Blocked reasons are the expiry reasons above, `resource_missing`,
`action_plugin_unavailable`, `policy_blocked` and
`manual_intervention_required`.

`actionable` is not permission. Approval still runs policy, preflight, health and
evidence checks, which can refuse.

## Risk

Risk says how much could go wrong. Confidence says how strong the evidence is.
Policy says whether the change is allowed. They are separate.

The level is the highest factor. The current version is `risk-v1`.

| Factor | Level |
| --- | --- |
| `criticality_high_in_production` | high |
| `reduction_large` (request falls by more than 40%) | high |
| `confidence_low` (low or not stated) | high |
| `stateful_workload` (label `consize.io/stateful=true`) | high |
| `rollout_in_progress` | high |
| `recent_restarts` | high |
| `environment_production`, `environment_unknown` | medium |
| `criticality_high` (outside production), `criticality_unconfirmed` | medium |
| `reduction_moderate` (more than 20%) | medium |
| `confidence_medium` | medium |
| `impact_unknown`, `replicas_unknown`, `single_replica`, `limit_missing` | medium |

A producer may state a higher level (`producer_stated`), never a lower one.
`not_assessed` lists signals that had no data. Do not read them as safe.

Risk is recorded when the proposal is created and is not recalculated. A local
policy file that selects on risk sees this level.

## Savings

| Term | Meaning |
| --- | --- |
| Technical impact | The change in requested CPU (millicores) or memory (bytes). Known without any price. |
| Estimated | Rate card applied to that change. |
| Operationally verified | The change passed health checks. Billing is not proven. |
| Financially realized | Billing data confirms it. Consize does not produce this. |

An estimate covers the changed container's request across the replicas last
observed. It ignores discounts, commitments and node packing, so lowering a
request may not lower a bill.

When a price cannot be calculated, `savings_estimate.status` is `unavailable`
and there is no amount. The proposal is still usable.

| `unavailable_reason` | Check |
| --- | --- |
| `pricing_not_configured` | Enable `pricing`. |
| `amount_has_no_price_source` | The producer gave an amount with no currency or source. |
| `price_inputs_unavailable` | The rate is zero, or the current request cannot be tied to one container. |
| `pricing_provider_failed` | Check the pricing plugin's health. |
| `pricing_evidence_invalid` | The plugin returned an incomplete or impossible estimate. |

`estimated_savings_monthly` is kept for older clients and reads `0` when the
price is unavailable. Use `savings_estimate.status`.

## Priority

`GET /api/recommendations` orders by:

1. Actionability: `actionable`, `in_progress`, `blocked`, `closed`.
2. Score, highest first.
3. Estimated amount in the configured pricing currency. Other currencies and
   unpriced proposals count as no amount.
4. Newest, then highest ID.

The score is at most 100 and each part is returned. The current version is
`rank-v1`.

| Part | Points |
| --- | --- |
| Confidence | high 30, medium 20 |
| Risk | low 30, medium 15 |
| Reduction | 25 × reduction ratio |
| Readiness | 5 for an owner, 5 for a known environment |
| Freshness | 5, falling to 0 over the proposal lifetime |

Filters: `status`, `resource_id`, `environment`, `confidence`, `risk` and `type`.
Pages hold 50 by default and 200 at most. A `409` means the order changed or the
cursor is older than five minutes; start again without a cursor.

The list reads all stored recommendations on each request.

## When a proposal is stuck

| You see | Do this |
| --- | --- |
| `resource_changed` or `expired_age` | Collect fresh evidence and generate again. |
| `resource_missing` or `resource_deleted` | Run discovery and confirm the workload exists. |
| `action_plugin_unavailable` | Check `GET /api/plugins`. |
| `policy_blocked` | Read `policy.reasons`. |
| `manual_intervention_required` | Reconcile, then recover. See [Durable Workers](../engineering/durable-workers.md). |
| `review_required` | Accept the recommendation, then execute. |
| `revision_conflict` | Read the recommendation again and resend with its `revision`. |
| `evidence_changed` or `proposal_no_longer_supported` | Regenerate and review the new proposal. |
| `metrics_unavailable` on accept | Check the metrics plugin, then retry. |
| A run stays `pending` | Runs execute in the API worker. Check that the server is running with it. |
| A proposal never expires | Expiry runs in the API worker. Check that the server is running with it. |

## Limits

- Review is one operator's decision. Independent approval is not provided.
- Evaluation does not verify applied changes or confirm billing savings.
