# Kubernetes preflight

Preflight inspects the live Deployment before Consize plans or applies a change.
It never stores anything in the cluster: the only write it sends is a server-side
dry run.

## When it runs

| Stage | Trigger | Effect of a blocking check |
| --- | --- | --- |
| `dry_run` | Planning a recommendation | The plan is returned with the failed checks |
| `submission` | Approving execution | No job is created; the error names the report |
| `dispatch` | The worker, just before mutating | The job is cancelled; nothing is changed |

The Kubernetes plugin also repeats the checks inside its own apply, so a change
made between dispatch and the write still stops it. Rollback does not run
preflight: restoring the captured state must stay possible while the workload is
unhealthy. It still refuses to overwrite external changes.

## Mandatory and advisory checks

A check is mandatory unless its `severity` is `advisory`. A mandatory check must
be `passed`; `blocked`, `failed` and `unknown` all block. An advisory check is
reported and never blocks. A report with no passed mandatory check is blocked.

## Check catalog

| Check | Severity | Blocks when | Reason codes |
| --- | --- | --- | --- |
| `workload` | mandatory | The Deployment is gone, was recreated (UID), or its spec, replica count or resources differ from the captured plan | `target_deleted`, `target_replaced`, `target_drifted` |
| `resources` | mandatory | A container is added or missing; anything but an existing CPU or memory request changes; a request rises, is not positive, exceeds its limit, or falls by more than 25%; nothing changes | `containers_changed`, `unsupported_change`, `request_increase`, `invalid_quantity`, `request_exceeds_limit`, `step_too_large`, `no_change` |
| `replicas` | mandatory | Scaled to zero | `scaled_to_zero` |
| `rollout` | mandatory | Paused, generation not observed, rollout incomplete or failed, replicas unavailable | `rollout_paused`, `generation_not_observed`, `rollout_in_progress`, `replicas_unavailable`, `rollout_failed` |
| `recent_change` | mandatory | A rollout, availability change, manual scale or autoscale inside the quiet window | `recently_changed` |
| `stability` | mandatory | A running pod of this Deployment cannot start or is crash looping, or restarted inside the quiet window; no pods can be found | `crash_loop`, `recent_restarts`, `selector_unreadable`, `pods_not_found` |
| `strategy` | advisory | Never; warns that `Recreate` stops every pod | `recreate_strategy` |
| `qos` | mandatory | The Pod QoS class would drop, or cannot be established. An omitted request counts as its limit | `qos_downgrade`, `qos_unsupported` |
| `hpa` | mandatory | An HPA scales on utilization of a request being changed | `hpa_conflict` |
| `vpa` | mandatory | A VPA targeting the Deployment can apply requests, or cannot be read | `vpa_conflict`, `vpa_unreadable` |
| `permissions` | mandatory | The identity may not `get` or `update` the Deployment | `permission_denied` |
| `server_dry_run` | mandatory | The API server or admission rejects the update, or would store something other than the plan | `admission_would_mutate` and the failure reasons below |

The CPU and memory policy limits are evaluated separately by the
[policy engine](policy.md), at approval and again at dispatch. The 25% bound
here applies to every container of the final patch.

### HPA and VPA behaviour

- HPAs that use absolute values, or utilization of a resource that does not
  change, are allowed. An HPA with no metrics is treated as CPU utilization.
- A VPA with `updateMode: "Off"` is allowed. `Auto` (also the default),
  `Initial`, `Recreate`, `InPlace` and `InPlaceOrRecreate` block, and an
  unrecognised mode blocks as unknown.
- A cluster whose API discovery shows no VPA resource passes the VPA check.

## Failure reasons

Any check that cannot reach the API is `unknown` and blocks. `retryable` says
whether the same recommendation may pass later.

| Reason | Retryable | Meaning and remediation |
| --- | --- | --- |
| `permission_denied` | no | RBAC denied the request. Grant the permissions below. |
| `authentication_failed` | no | Renew the service account credentials. |
| `admission_rejected` | no | A webhook, admission policy, quota or limit range refused the change. |
| `admission_unavailable` | yes | An admission webhook could not be called. |
| `dry_run_unsupported` | no | A webhook does not declare that it supports dry run. |
| `invalid_patch` | no | The patched object is invalid. |
| `conflict` | yes | The object kept changing during the check. |
| `not_found` | no | An object or API is missing. |
| `timeout` | yes | The API server did not answer in time. |
| `api_unavailable` | yes | Any other API failure. |

The built-in plugin reports these fixed descriptions and never copies API server
or admission error text into a report. For other plugins, Consize redacts
token-like strings and sensitive keys in reports, but the plugin is responsible
for what else its messages say.

A blocked dispatch cancels the job even when the reason is retryable. Submit a
new recommendation once the cause is gone.

## Server-side dry run

The dry run sends the exact update with `dryRun=All`, so authentication, RBAC,
defaulting, admission and validation all run and nothing is stored. It has
limits:

- It does not schedule pods, so it cannot prove the new pods fit on a node.
- Pod-level admission runs when pods are created, not on the Deployment update.
- Quotas and policies can change between the dry run and the write.
- A mutating webhook that would alter the stored Deployment blocks the change,
  because Consize could not then recognise its own result.

## Permissions

The identity Consize applies changes with needs, in each target namespace:

| Resource | Verbs |
| --- | --- |
| `apps/deployments` | `get`, `list`, `watch`, `update` |
| `pods` | `list` |
| `autoscaling/horizontalpodautoscalers` | `list` |
| `autoscaling.k8s.io/verticalpodautoscalers` | `list` (only where VPA is installed) |

[`examples/rbac/kubernetes-apply.yaml`](https://github.com/consize-oss/consize/blob/main/examples/rbac/kubernetes-apply.yaml)
grants exactly these. Permission reviews (`selfsubjectaccessreviews`) are
allowed to every authenticated identity by default.

## Report lifecycle

Each run at one of those three stages produces one report, as does a block from
the plugin's recheck during apply. An operator can also
[ask for a report](safety-api.md#preflight); it is evidence only. Planning the same recommendation again runs
the checks again, unless you supply your own `Idempotency-Key`, which returns
the recorded result. A repeat returns the originally recorded plan with the new
checks; the stored action keeps the first result, and the audit history has both.
Each report has: a schema version, an ID, every check, the reason
codes, the live object's UID, resource version and generation, and what it was
bound to (recommendation, the policy decision the action was approved or planned
under, action mode, plugin version and artifact digest, plan digest). A report
holds at most 32 checks; a plugin that sends more is blocked.

A report expires after `preflight.ttl` (default `5m`, between `30s` and `10m`).
The worker never acts on the approval-time report: it runs preflight again,
records the approval report as expired if it has lapsed, and refuses to mutate
if its own report expires first.

Reports are stored on the job (`preflight_report`) and in the audit history
under the `preflight` family, with events `preflight.started`, `passed`,
`blocked`, `failed` and `expired`, plus the operation events of the API. Query them with
`GET /api/audit?family=preflight`. Blocked submissions create no job, so the
audit event is their record. A very large report drops evidence fields, then
messages, to fit the audit limit; check IDs, statuses and reason codes remain.
If the audit event cannot be written, the action does not proceed.

## Configuration

```json
{
  "preflight": {"ttl": "5m"},
  "kubernetes": {"recent_change_window": "10m"}
}
```

`recent_change_window` is the quiet period for `recent_change` and restart
detection (default `10m`, at least `1m`). Recent changes are read from the
Deployment's `Progressing` and `Available` conditions, `scale` entries in its
managed fields, and HPA `lastScaleTime`. A change the API does not record there
is not detected by that check; the `workload` and `rollout` checks still apply.

## Plugin authors

`PreflightCheck` has optional `severity`, `reason_code`, `observed`, `expected`,
`remediation` and `retryable` fields. A plugin that sets none of them behaves as
before: every check is mandatory.

## Testing against a cluster

```sh
kind create cluster --name consize-preflight --kubeconfig /tmp/preflight.kubeconfig
CONSIZE_PREFLIGHT_TEST_KUBECONFIG=/tmp/preflight.kubeconfig \
  go test -run IsolatedKubernetesPreflight ./pkg/plugins/kubernetes
kind delete cluster --name consize-preflight
```

The test refuses any context that is not a kind cluster.
