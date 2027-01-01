# Configuration

Consize can be configured to control what it observes, what it can change, and how it operates in your environment.

This page is the reference list of configuration options. For task-based walkthroughs, see [Production Installation](../getting-started/installation.md) and [Environments](../guides/environments.md).

## Plugin instances

See [Plugin runtime](plugin-runtime.md) for package manifests, scoped instance configuration, secret references, compatibility, health and lifecycle behavior.

## Policy

The `policy.path` setting selects a local policy file. See [Policy](policy.md) for the schema, precedence, built-in default and reload procedure.

## Preflight

`preflight.ttl` sets how long a passed preflight report stays valid, and
`kubernetes.recent_change_window` how long a rolled or scaled Deployment stays
ineligible. See [Kubernetes preflight](preflight.md).

## Durable storage

| Variable | Default | Description |
|---|---|---|
| `CONSIZE_DATABASE_URL` | unset | PostgreSQL connection URL shared by the API and worker. Required for production durable storage. Inject it from a secret and require TLS outside trusted local networks. |

The JSON `state_path` configuration is limited to the single-process local lab. PostgreSQL owns production migrations, constraints, restart recovery, and concurrent API/worker access. See [Durable storage and schema evolution](../engineering/durable-storage.md).

## Action worker

The `worker` object in local JSON configuration controls polling, claim leases, heartbeat intervals, phase timeouts and retry limits. See [Durable workers](../engineering/durable-workers.md) for defaults, validation and upgrade procedures. These settings do not change verification thresholds or permit automatic approval.

## Collection

| Variable | Default | Description |
|---|---|---|
| `CONSIZE_NAMESPACES` | empty (cluster-wide) | Comma-separated namespaces to scope collection to, e.g. `boutique,payments,checkout` |
| `CONSIZE_MIN_DATA_DAYS` | `5` | Minimum distinct days of data required before a recommendation is generated. Confidence scores scale with data volume regardless of this setting. |

## Verification

| Variable | Default | Description |
|---|---|---|
| `CONSIZE_SUSTAINED_MINUTES` | `5` | How long a signal must stay past its regression threshold before it counts as a breach and triggers rollback |
| `CONSIZE_SLI_ERROR_EXPR` | unset (off) | Optional PromQL expression for an app-level error-rate signal. Off by default until you provide app-level labels. |
| `CONSIZE_SLI_P99_EXPR` | unset (off) | Optional PromQL expression for an app-level p99 latency signal |

The `verification` object in local JSON configuration also accepts optional rule settings: `max_memory_p95_increase_bytes`, `max_cpu_p95_increase_cores`, `min_available_ratio`, `warning_policy` (`complete` or `review`) and `advisory_checks`. Omitted values use conservative defaults and unsafe or contradictory values are rejected. `warm_up`, `query_step`, `consecutive_pass` and `consecutive_fail` are applied by the verification worker. See [Verification model](verification.md).

Without zero-instrumentation SLIs (restarts, OOM kills, evictions, CPU throttling), verification still runs, see [The Safety Net](../concepts/safety-net.md) for the default signal set and verdict logic.

## Cloud database metrics

| Variable | Default | Description |
|---|---|---|
| `CONSIZE_DBMETRICS` | `none` (Kubernetes-only) | Selects the DB metrics source: `none`, `cloudwatch` (AWS RDS), or `cloudmonitoring` (GCP Cloud SQL) |
| `CONSIZE_AWS_REGION` | `us-east-1` | AWS region, used when `CONSIZE_DBMETRICS=cloudwatch` |
| `CONSIZE_GCP_PROJECT` | inferred from service account key | GCP project, used when `CONSIZE_DBMETRICS=cloudmonitoring` |
| `CONSIZE_DB_FILTER` | unset | Optional filter limiting which DB instances are collected |

For the exact IAM permissions these require, see [Production Installation](../getting-started/installation.md#cloud-provider-credentials). For which providers and services are supported at all, see [Supported Platforms](supported-platforms.md).

## Recommendation lifetime

Set `recommender.recommendation_ttl` in the configuration file to a duration from
`1m` to `720h`. The default is `24h`. An invalid value stops startup. See
[Recommendation lifecycle](recommendation-lifecycle.md#expiry).

## Scheduled evaluation

Scheduled runs are off by default. They also need `recommender.enabled`.

```yaml
recommender:
  evaluation:
    enabled: true
    interval: 1h
    max_resources: 100
```

`interval` is `1m` to `24h`. `max_resources` is `1` to `500`; a run that leaves
resources out reports `truncated`. Each run reads metrics for every selected
resource, so set the interval with the metrics provider's limits in mind. See
[Evaluation runs](recommendation-lifecycle.md#evaluation-runs).

## Recommendation retention

| Variable | Default | Description |
|---|---|---|
| `CONSIZE_REC_RETENTION` | `168h` (7 days) | How long superseded recommendations are kept before pruning. Applied, verified, rolled-back, and pending recommendations are never pruned. |

## Authentication

| Variable | Default | Description |
|---|---|---|
| `CONSIZE_AUTH_REQUIRED` | `false` | Whether login is enforced on the API/UI |
| `CONSIZE_BOOTSTRAP_ADMIN` | unset | `"email:password"`, creates the first admin account, and only while the users table is empty |

## Namespace and RBAC scoping

Collection scope, write scope, and automatic-application eligibility are configured through Helm values and Kubernetes labels rather than environment variables, see [Environments](../guides/environments.md) for the `collector.namespaces` / `rbac.writer.namespaces` values and the `consize.savings.dev/auto-apply` label.

## Secrets

Metrics connection, Slack notifications, and GitHub integration are configured through Kubernetes secrets (`consize-store`, `consize-alerts`, `consize-github`), see [Production Installation](../getting-started/installation.md#2-configure-your-metrics-connection) for the exact commands.

## Helm values

Production installations use Helm values to configure Consize. See [Production Installation](../getting-started/installation.md#6-install-consize-with-helm) for the install commands.

## Next steps

* [Production Installation](../getting-started/installation.md)
* [Supported Platforms](supported-platforms.md)
* [API Reference](api.md)
* [The Safety Net](../concepts/safety-net.md)
* [Environments](../guides/environments.md)
* [Kubernetes Rightsizing](../guides/rightsizing.md)

## v0.3 Prometheus client

For the current plugin's JSON `prometheus.transport` configuration, secret
references, TLS, limits, safe diagnostics and failure codes, see
[Prometheus client configuration](prometheus-client.md).

## v0.3 Kubernetes discovery

For explicit kubeconfig context selection, namespace allowlists, Deployment label
selectors, complete-scan diagnostics, limits and least-privilege RBAC, see
[Kubernetes Deployment discovery](kubernetes-discovery.md).

## Evidence collection

The optional `collection` section controls durable manual/periodic evidence
operations. Scheduling is off by default; it runs alongside the existing action
worker in `consize serve`. See [configuration, API and recovery](evidence-collection.md)
for the complete setup and retention rules.

## Continuous discovery

The optional `discovery` section controls durable periodic scans and registry
absence thresholds. Scheduling is off by default. See
[continuous discovery](continuous-discovery.md) for manual rescans, scope safety,
recovery, lifecycle semantics and limits.

## Kubernetes write identity

`kubernetes.write_auth` (`kubeconfig`, optional `context`) is required to apply
or roll back a change. Without it the connection is read-only. See
[read and write identities](kubernetes-access.md#read-and-write-identities).

## Kubernetes discovery credentials

`kubernetes.discovery_auth` optionally selects a separate read-only kubeconfig
and context for the same verified endpoint as the existing Kubernetes client.
Omission preserves the existing credential selection. See
[Kubernetes access](kubernetes-access.md) for in-cluster tokens, list-only RBAC,
health probes, failure classes and recovery.

## Independent source observations

Prometheus `source_scrape_interval` and `source_timestamp_queries` bind actual
upstream scrape facts into evidence quality context. See
[Real-source evidence qualification](evidence-qualification.md) for the contract,
setup and the distinction between scrape observations and query evaluation points.
