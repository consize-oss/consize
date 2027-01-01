# Kubernetes action plugin

The `kubernetes` plugin changes one thing: the CPU or memory **requests** of the
containers in a Deployment. It is a direct path that works without GitOps. The
core never depends on it, so it can be left out or replaced.

## Capabilities

| Capability | What it means here |
| --- | --- |
| `action.plan` | Reads the Deployment, builds the exact change and runs [preflight](preflight.md). Stores nothing |
| `action.preflight` | Repeats the live checks, including a server-side dry run |
| `action.execute` | Applies a sealed plan carrying an execution envelope |
| `action.parameter_patch` | The action takes a resource patch as its parameter |
| `resource.discover` | Finds Deployments; see [discovery](kubernetes-discovery.md) |

The only action type is `k8s.patch_resources`, on Deployments. Rollback,
inspection and readiness come with the recovery contract.

One plan changes either CPU or memory. It targets one named container, or
spreads a workload total across all containers. A request may fall by at most
25%. Limits, images, replicas and every other field are never changed.

## Plan

Alongside the captured `original` and `target` state, `diff` holds:

- `changes`: one entry per value written, with `container`, `path`, `resource`,
  `before` and `after`.
- `patch_type`: `update`. The plugin reads the object and updates it with its
  `resourceVersion`, so a concurrent write is rejected by the API server rather
  than merged.
- `change_digest`: a SHA-256 seal over the resource, action, namespace, name,
  patch and both states.

The seal catches a plan altered or corrupted after planning. It is not a
signature: someone who can rewrite a stored plan can also recompute it. The
worker's stored plan digest and [approvals](safety-api.md) are separate controls.

## Apply

The plugin refuses to apply, before it calls the cluster, unless all of these
hold. The worker then cancels the job, and the reason code appears on the
`execution_authorization` check of the preflight report. A job whose Deployment
is already at the target never asks the plugin to apply.

| Reason code | Refused because |
| --- | --- |
| `envelope_missing` | No execution envelope with a dispatch ID and plan digest |
| `envelope_expired` | The worker's lease has lapsed |
| `unsupported_action` | Another action type (direct callers only; the plugin runtime rejects it first) |
| `resource_missing` | The plan names no resource (direct callers only, likewise) |
| `plugin_version_mismatch` | The plan was made by another plugin version (direct callers only, likewise) |
| `plan_altered` | The seal is missing or does not match |

Then the live object decides:

| Live Deployment | Result |
| --- | --- |
| Already at the target | Success with outcome `no_change`; nothing is written |
| Matches the captured original | Preflight runs again, then the update is sent |
| Anything else | Refused as drifted; nothing is written |

A conflicting write is attempted up to three times, re-reading and re-checking
each time. A result's `evidence` records `outcome` (`applied`, `restored` or
`no_change`), `uid`, `resource_version` and `generation`.

## Rollback

Rollback restores the captured requests and limits of every container. It writes
only while the Deployment still matches what was applied; any other change to its
spec, or a recreated Deployment, stops it for a person to resolve. Rolling back
twice is a no-op.

Rollback needs no envelope and skips preflight, so that recovery works while the
workload is unhealthy. It verifies the seal when there is one.

## Field manager

Updates are sent with the field manager `consize`, visible in
`metadata.managedFields`. It records who wrote; it does not lock the fields. A
GitOps controller or another writer can still change them, which Consize then
reports as drift.

## Permissions

Changes need a write identity; see
[read and write identities](kubernetes-access.md#read-and-write-identities).
Bind [`kubernetes-read.yaml`](https://github.com/consize-oss/consize/blob/main/examples/rbac/kubernetes-read.yaml)
to the read identity and
[`kubernetes-write.yaml`](https://github.com/consize-oss/consize/blob/main/examples/rbac/kubernetes-write.yaml)
to the write identity, per namespace. If the write identity may not update a
Deployment, preflight blocks with `permission_denied`.

## Failures

API failures are reduced to a fixed code. The server's message, which can contain
object contents and identities, is dropped.

| Code | Write outcome | What to do |
| --- | --- | --- |
| `authentication` | Nothing was written | Renew the credential |
| `forbidden` | Nothing was written | Check the role, then any `ResourceQuota`, `LimitRange` or admission policy |
| `request` | Nothing was written | The object is gone, or validation or admission rejected the change |
| `conflict` | Nothing was written | Something else keeps writing the Deployment |
| `rate_limited` | Nothing was written | Wait; the worker backs off and retries |
| `timeout`, `network`, `canceled`, `server` | **May have happened** | The worker reads the live object before deciding |

The worker records the code in the job history, for example
`... reconcile live state before retry (forbidden)`. A refusal of the identity
(`authentication` or `forbidden`) ends the attempt. It treats every other failed
write as unconfirmed and reads the live object before trying again. Code calling the
plugin package directly also gets an `ActionError` with the operation and write
outcome.

Never repeat a write with an unknown outcome by hand without reading the
Deployment first. Running the same plan again is safe: it writes nothing if the
target is already in place.

## Upgrading

**Finish or roll back all actions before upgrading Consize or changing the
Kubernetes plugin's configuration.** An action is tied to the binary and
configuration that planned it. With the built-in plugin, the worker can no longer
inspect, apply or roll back an older action, which ends in
`manual_intervention`. A separately installed plugin keeps its earlier release
for inspection and rollback. See the
[plugin runtime](plugin-runtime.md) rules.

Plans made before plans were sealed cannot be applied; generate and approve a new
recommendation.

## Limitations

- Deployments only; no StatefulSets, DaemonSets or Jobs.
- CPU and memory are separate actions.
- When the plugin runs as a separate executable, preflight refusals and provider
  denials keep their codes, but other API failures cross the process boundary as
  a message only, so the job history records no code.
- A worker that predates execution envelopes cannot apply with this plugin.

## Testing against an API server

The opt-in tests need a disposable API server with RBAC and an administrator
kubeconfig, such as one started from
[`envtest`](https://book.kubebuilder.io/reference/envtest.html) binaries. They
create namespaces and do not need nodes.

```console
CONSIZE_APISERVER_KUBECONFIG=/path/to/kubeconfig \
  go test -run APIServer ./pkg/plugins/kubernetes
```

The read and write identity rules are tested against a cluster with nodes, using
real ServiceAccount tokens and the shipped RBAC examples. Use a disposable
cluster with an administrator kubeconfig; it takes a few minutes, mostly waiting
out the recent change window.

```sh
kind create cluster --name consize-identity --kubeconfig /tmp/consize-identity
CONSIZE_IDENTITY_TEST_KUBECONFIG=/tmp/consize-identity \
  go test -run TestClusterProviderIdentities -timeout 12m ./pkg/plugins/kubernetes
kind delete cluster --name consize-identity --kubeconfig /tmp/consize-identity
```
