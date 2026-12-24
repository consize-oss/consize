# Headroom recommender

CON-25 completes the built-in `prometheus-headroom-v1` capability. Its calculation version is **2.0.0**. The stable capability ID is retained so existing configuration keeps resolving; every new proposal records the semantic algorithm version.

The algorithm consumes a detached resource snapshot and qualified, sealed evidence. It returns one decision per configured resource kind and regular container: `actionable`, `no_op`, `blocked`, or `insufficient_evidence`. One rejected target does not suppress independent usable targets. This is a recommendation, not approval to execute or evidence of financial savings.

## Configuration

Existing configuration continues to evaluate memory. Opt into both dimensions:

```json
{
  "recommender": {
    "enabled": true,
    "metrics_plugin_id": "prometheus-metrics",
    "action_plugin_id": "kubernetes-action",
    "resource_kinds": ["cpu", "memory"],
    "headroom_ratio": 1.5,
    "min_reduction_ratio": 0.1,
    "max_reduction_ratio": 0.25,
    "limit_strategy": "preserve",
    "bounds": {
      "cpu": {"minimum_request": 10, "minimum_change": 1, "rounding": 1},
      "memory": {"minimum_request": 16777216, "minimum_change": 1048576, "rounding": 1048576}
    }
  }
}
```

CPU request bounds are integer millicores. Memory bounds are integer bytes. `resource_kind` still selects a single dimension; its `metric_key`, `current_request_key` and `current_limit_key` overrides remain supported. For CPU the defaults are `cpu_cores_p95`, `cpu_request_millicores` and `cpu_limit_millicores`. For memory they remain the existing memory keys. Per-kind `bounds` apply after defaults; the singular bound fields apply to the primary `resource_kind`.

The default minimum request is 10 millicores / 16 MiB; minimum absolute change and rounding are 1 millicore / 1 MiB. `no_change_tolerance` is a non-negative integer in the same request units, default zero. A reduction at or below tolerance is a no-op. Unknown kinds, duplicate dimensions, unsupported limit strategies, non-finite ratios, negative bounds and a reduction above 25% are configuration errors. Headroom must be between 1 and 100, and minimum reduction cannot exceed maximum reduction.

## Calculation

1. Require a positive current request, compatible limit, usable measurement and the existing quality/confidence gates.
2. Convert observed CPU cores to millicores; memory is already bytes.
3. Compute `ceil(observed × headroom × unit_scale)` using exact decimal rational arithmetic over the supplied measurement and ratio. Kubernetes quantities and bounds remain integers; no request is calculated through a float-to-int truncation.
4. Raise the candidate to both `ceil(current × (1 − max_reduction_ratio))` and the minimum request.
5. Round upward to the configured integer quantum.
6. Return a no-op if the candidate is at least the current request, the absolute or ratio reduction is too small, or it is within tolerance.

Zero or missing usage never becomes a zero request. Non-finite, negative, overflowing and inexact integer inputs produce explicit withheld decisions. JSON input decoding preserves integer precision.

Worked examples at the defaults:

- Memory request 512 MiB, p95 100 MiB: headroom suggests 150 MiB; the 25% cap raises the proposal to **384 MiB**. A 1 GiB limit is preserved.
- CPU request 1000m, p95 0.5001 cores: headroom gives 750.15m; upward rounding gives **751m**.
- Memory request 512 MiB, p95 400 MiB: headroom requires 600 MiB, so **no safe reduction** is proposed.
- An app requesting 512 MiB and sidecar requesting 128 MiB, with qualified per-container usage, can independently receive **384 MiB** and **96 MiB** proposals. Workload usage is never divided according to request shares.
- Missing per-container evidence in a multi-container workload yields `container_evidence_missing`. An absent limit is allowed under `preserve`, and blocked under `require_limit`.

## Container identity and provenance

Discovery's versioned mapper supplies exact regular-container names and canonical string quantities. Metrics retain ownership-validated series until the per-container summaries are calculated. The source queries are reused; collecting container summaries does not issue additional Prometheus requests.

Scoped signals use `container:<name>:<signal>`, for example `container:app:cpu_cores_p95`. Each record is sealed with `mapping_container`, units, coverage, query/source-quality identity and aggregation details. Missing/partial container observations cannot inherit another container's values or completeness. Existing aggregate signals remain available for verification and reporting.

For compatibility, an explicitly single regular container may consume aggregate evidence when there are no long-running init sidecars. Legacy flat resource inputs retain the aggregate contract. Multi-container inputs always require named evidence. Restartable init containers are not mutation targets in this milestone.

All existing output limits remain enforced, including the 256-record snapshot budget. Large container inventories exceeding that budget fail collection explicitly; records are not silently dropped. Forecasting, horizontal scaling, seasonality and the broader workload-stability framework belong to their existing tickets, including CON-23.

## Explainability and persistence

`parameters.headroom` records the calculation version, complete configuration snapshot, frozen resource configuration/metadata, exact target, units, measured value, retained-headroom setting, current/proposed requests, applied bounds, and resource/input fingerprints. Evidence records and references are immutable snapshots. CPU and memory decisions expose quality and confidence separately from risk.

The resource fingerprint excludes registry clocks but includes provider identity/version, incarnation metadata, current state, lifecycle, environment and criticality. The input fingerprint additionally binds algorithm version, target scope, configuration and sorted evidence identities.

Creating a bound proposal is serialized with the resource record. Identical active inputs return the existing ID, including after restart or concurrent delivery. New inputs supersede pending/planned/approved proposals for the same algorithm and exact target scope; other containers and dimensions remain independent. Executing/terminal history is retained. A stale resource snapshot cannot create, plan, authorize or dispatch a bound proposal. Regeneration supersedes stale pending output.

A named Kubernetes patch applies only to the named regular container. Providers lacking exact-container reads fail planning rather than applying an aggregate patch. Plan preparation checks the provider UID/version and captures all containers for exact apply/recovery. The registry's applied state retains workload totals, while the recovery snapshot preserves unequal sidecars and unchanged limits.

## API and replacement algorithms

`POST /api/recommendations/generate?resource_id=...` returns `recommendations`, `evidence` and additive `evaluations`. Each evaluation has a stable code, status, message, target, optional quality assessment and an actionable proposal when applicable. All-quality-failure requests retain their existing HTTP 400 quality response, now with evaluations; no-op/other withheld decisions return HTTP 200 with an empty recommendations array. Configuration/provider failures remain errors.

The optional `plugin.RecommendationEvaluator` contract extends the existing registered recommender capability. Older plugins implementing only `Recommend` continue to work through the managed adapter. Provider output is validated, detached and bounded before core persistence; the workflow does not instantiate a concrete headroom engine.

## Validation

Fast tests: `go test ./internal/recommender ./internal/store ./pkg/plugin ./pkg/plugins/prometheus ./pkg/plugins/kubernetes ./internal/api ./internal/safety ./internal/orchestrator`.

PostgreSQL concurrency/restart tests use the existing `CONSIZE_TEST_DATABASE_URL` fixture or the CI test-container setup. `CI=true go test ./internal/store -run 'TestBoundRecommendation|TestPostgres'` starts and cleans up a disposable PostgreSQL container when no test URL is supplied.

`go test ./internal/recommender/calculation -fuzz FuzzIntegerHeadroomSafety -fuzztime 15s` checks positivity, rounding and maximum-reduction invariants over extreme inputs. Race tests cover concurrent proposal persistence. The end-to-end API and provider tests qualify contract/persistence and exact container apply/rollback with controlled fixtures; they do not claim a new live-cluster production qualification run.
