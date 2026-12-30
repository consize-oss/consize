---
description: Initialize, validate and start a local Consize 0.3.0-alpha installation, then reach your first discovered Deployment and collected evidence.
---

# Local Quickstart (v0.3 alpha)

This is the supported path for running the v0.3 alpha on one machine against a Kubernetes cluster and a Prometheus you already have. It stores state in a local file and listens on loopback only. For clusters, see [Production Installation](installation.md).

Nothing here creates sample resources, recommendations, savings or audit history. A fresh install is empty until real discovery and evidence collection run.

## Prerequisites

| Need | Check |
|---|---|
| Go 1.26 (building from source) | `go version` |
| `kubectl` with access to the target cluster | `kubectl config get-contexts` |
| Prometheus scraping cAdvisor and kube-state-metrics | `curl http://127.0.0.1:9090/-/ready` |

For a cluster Prometheus, forward it first: `kubectl -n monitoring port-forward svc/consize-prometheus-server 9090:80`.

## 1. Initialize

```sh
consize init -kube-context docker-desktop -cluster-id docker-desktop
```

This writes `.consize/config.json` (mode `0600`) and creates `.consize/` (mode `0700`). The command:

- never uses your kubeconfig `current-context` unless you pass `-use-current-context`. Without a context, Kubernetes discovery is written as disabled and the reason is printed;
- never writes credentials. API tokens, if you enable auth with `-auth`, are read from `CONSIZE_ADMIN_TOKEN` at runtime;
- is safe to repeat: the same options report `unchanged`, and a different existing config is kept unless you pass `-force` (the old file is saved as `config.json.bak`).

Pass `-json` for machine-readable output.

## 2. Diagnose

```sh
consize doctor
```

`doctor` checks each layer and says which one failed and how to fix it. It never changes state and never prints secret values.

| Layer | What is checked |
|---|---|
| `config` | Strict parse. Unknown fields are rejected by name. |
| `secrets` | Credentials embedded in the file (reported by path only). |
| `auth` | Token environment variables are set when auth is enabled. |
| `storage` | State file or `CONSIZE_DATABASE_URL`: reachable, valid, migration state. |
| `kubernetes` | Kubeconfig readable, context exists, target server shown for confirmation, plugin health and RBAC. |
| `prometheus` | Reachable, ready, and `container_memory_working_set_bytes` and `kube_pod_container_status_restarts_total` have series. |
| `plugins` | Registration, compatibility and capability bindings. |
| `network` | The API address is free. |

It ends with the workflow stages (`discovery`, `evidence`, `recommendations`, `actions`, `verification`) as `available`, `blocked` or `disabled`, with the reason.

Exit codes: `0` no failures (warnings allowed), `3` one or more checks failed, `2` bad command-line usage. Use `-json` for the `consize.diagnostics/v1` document (`schema_version`, `ok`, `checks[]`, `stages[]`).

## 3. Start

```sh
consize serve -config .consize/config.json
```

The API address is printed once the listener is bound: `Consize API ready on http://127.0.0.1:8080`. If the port is taken, `serve` stops and tells you to choose another with `-addr`. If startup fails, the error points you back to `consize doctor`. `Ctrl-C` or `SIGTERM` stops the HTTP server and the worker and releases the state lock; durable state is kept.

Start the UI against that address:

```sh
cd ui && NEXT_PUBLIC_CONSIZE_API_BASE_URL=http://127.0.0.1:8080 npm run dev
```

Authentication is off by default for local use, so the API accepts only loopback addresses. The bundled UI does not send tokens yet; enable `-auth` only to test the API directly.

## 4. First discovery and evidence

With `serve` running, trigger discovery through the API. The `consize discover` command opens the state file directly, so it cannot run while `serve` holds the lock.

```sh
curl -s -X POST http://127.0.0.1:8080/api/discovery
curl -s http://127.0.0.1:8080/api/resources/inventory
```

The first call returns the result per provider; the second lists discovered resources. A zero count or a mapping failure is reported in the result. Fix it before continuing.

Then request evidence for one discovered resource, using its `id` from the inventory:

```sh
curl -s -X POST http://127.0.0.1:8080/api/evidence/collections \
  -H 'Content-Type: application/json' -d '{"resource_id":"RESOURCE_ID"}'
```

A request is rejected with `400` when the resource or window is not eligible, and `409` while another collection for it is pending. When Prometheus holds less history than the configured window, Consize reports insufficient evidence instead of producing a recommendation.

To run both on a schedule, set `discovery.enabled` and `collection.enabled` in the config. Scheduled discovery requires the Kubernetes plugin to be enabled.

## Optional: demo data

`consize serve -demo` seeds synthetic data for design review only. Use a separate, disposable config and state path; never combine it with a real cluster. To remove it, stop the server and delete that state file.

## Upgrade, backup, reset, rollback, uninstall

These are separate operations. None of them runs automatically.

| Goal | Command | Notes |
|---|---|---|
| Check before upgrading | `consize storage status -state .consize/state.json` | Reports schema version and migration state. |
| Back up | `consize storage backup -state .consize/state.json -backup backup.json` | Writes the file and a `.sha256`. Stop `serve` first or the state lock blocks it. |
| Upgrade | Replace the binary, run `consize doctor`, then `consize serve`. | The schema is migrated on first start. Back up first. |
| Roll back | Reinstall the previous binary, then `consize storage restore -state .consize/state.json -backup backup.json`. | A newer schema cannot be read by an older binary; restore the pre-upgrade backup. |
| Reset (development only) | `consize storage reset -state .consize/state.json -confirm "ERASE LOCAL STATE"` | The previous file is archived, not deleted. |
| Uninstall | Stop `serve`, remove the binary, then decide about `.consize/`. | Consize never deletes your data directory. It holds state, audit log and config; remove it yourself if you want it gone. |

PostgreSQL installs use `pg_dump` and `pg_restore` for backup and restore; see [Durable storage](../engineering/durable-storage.md).

## Troubleshooting

| Symptom | Layer | Likely cause and fix |
|---|---|---|
| `unknown field "x"` | config | Field name is wrong or from another version. Compare with `consize init` output. |
| `configuration embeds credentials at: $.path` | secrets | Move the value to an environment variable and reference it. |
| `token environment variables are not set` | auth | Export the named variable before `serve`. |
| `address ... is already in use` | network | Another process holds the port. Use `-addr 127.0.0.1:PORT`. |
| `state store already owned` | storage | Another `serve` or `worker` is using the same state file. Stop it first. |
| `storage schema is invalid` | storage | Corrupt or hand-edited state. Restore a backup. |
| `context "x" does not exist` | kubernetes | Pick a name from `kubectl config get-contexts`. |
| `kubernetes.context is unset` (warning) | kubernetes | Set it so actions cannot target the wrong cluster. |
| `Prometheus is unreachable` | prometheus | Wrong URL, or the port-forward is not running. |
| `... has no series` | prometheus | Scrape cAdvisor, or install kube-state-metrics. |
| `plugins cannot be registered` | plugins | Compatibility or capability binding. The message names the field. |
