---
description: Install, validate, start and diagnose a local Consize 0.3.0-alpha installation, then reach your first discovered Deployment and collected evidence.
---

# Local Quickstart (v0.3 alpha)

This is the one supported way to run Consize 0.3.0-alpha on a single machine: build the `consize` binary from source, keep state in a local file, and point it at a Kubernetes cluster and a Prometheus you already have. For a cluster install, see [Production Installation](installation.md).

Nothing here creates sample resources, recommendations, savings or audit history. A fresh install is empty until real discovery and evidence collection run.

## Supported platforms

| | Supported | Not supported |
|---|---|---|
| Operating system | macOS and Linux | Windows (the process and state-lock handling is Unix-only) |
| Architecture | `amd64`, `arm64` | |
| Install method | Build from source (this page) | Other modes (container image, Helm chart for v0.3) are not part of the alpha path and are not described here |
| Storage | Local JSON state file (this page); PostgreSQL via `CONSIZE_DATABASE_URL` for production | |

Toolchain versions are pinned in the repository: Go in [`.go-version`](https://github.com/consize-oss/consize/blob/main/.go-version) (and `go.mod`), Node.js in [`.node-version`](https://github.com/consize-oss/consize/blob/main/.node-version). Use those, not whatever is installed.

## Prerequisites

| Need | Check |
|---|---|
| Go and Node.js at the pinned versions | `go version`, `node --version` |
| `kubectl` with access to the target cluster | `kubectl config get-contexts` |
| Prometheus scraping cAdvisor and kube-state-metrics | `curl http://127.0.0.1:9090/-/ready` |

For a cluster Prometheus, forward it first and leave it running: `kubectl -n monitoring port-forward svc/consize-prometheus-server 9090:80`.

Scraping these two sources is enough for `doctor` to pass and for discovery, but not for recommendations. Those also need:

- the [ownership labels](../reference/prometheus-mapping.md) on every series, which stock cAdvisor and kube-state-metrics do not provide;
- `prometheus.source_scrape_interval` and `prometheus.source_timestamp_queries` in the config, which `init` does not write. See [source-quality configuration](../reference/evidence-qualification.md#source-quality-configuration).

Build the binary:

```sh
git clone https://github.com/consize-oss/consize.git && cd consize
go build -o consize ./cmd/consize
```

## 1. Initialize

```sh
./consize init -kube-context docker-desktop -cluster-id docker-desktop
```

This writes `.consize/config.json` (mode `0600`) and creates `.consize/` (mode `0700`). It:

- **never uses your kubeconfig `current-context` unless you confirm it** with `-use-current-context`. Without a context, Kubernetes discovery, recommendations and verification are written as disabled and the reason is printed;
- **never writes credentials.** With `-auth`, the file holds only the names of the environment variables that supply them;
- **is safe to repeat.** The same options report `unchanged`; a different existing config is kept unless you pass `-force`, which saves the old file as `config.json.bak`;
- sets conservative defaults: verification on, automatic rollback on failure and on timeout, and nothing applied without explicit approval.

Useful flags: `-namespaces a,b` limits discovery, `-prometheus-url`, `-kubeconfig`, `-json`.

## 2. Diagnose

```sh
./consize doctor
```

`doctor` checks each layer and says which one failed and how to fix it. It never changes state and never prints secret values.

| Layer | What is checked |
|---|---|
| `config` | Strict parse. Unknown fields are rejected by name. |
| `secrets` | Credentials embedded in the file (reported by path only). |
| `auth` | API tokens are set and long enough. With accounts on: the public address, its certificate, cookie mode, the encryption key and whether it opens what the database holds, and whether there is an administrator. |
| `email` | The mail server accepts the connection, encryption and password. No message is sent. |
| `sso` | The identity provider answers and its settings match. |
| `storage` | State file or `CONSIZE_DATABASE_URL`: reachable, valid, migration state. |
| `kubernetes` | Kubeconfig readable, context exists, the target server is shown so you can confirm it, and whether the identity may list Deployments. An unreachable cluster, rejected credentials and missing permissions are reported separately. |
| `prometheus` | Reachable and ready, authentication accepted, and `container_memory_working_set_bytes` and `kube_pod_container_status_restarts_total` have series. |
| `plugins` | Registration, compatibility and capability bindings. |
| `network` | The API address is free. |

It ends with the workflow stages (`discovery`, `evidence`, `recommendations`, `actions`, `verification`) as `available`, `blocked` or `disabled`, with the reason.

A check fails only if Consize would not start or would lock people out. A mail server or identity provider that is down is a warning, so it never stops `up`.

**Exit codes** (the same across `doctor`, `status` and `first-run`): `0` success (warnings allowed), `2` bad usage, `3` a check failed or the instance is unhealthy, `4` not running. `-json` prints the `consize.diagnostics/v1` document: `schema_version`, `ok`, `checks[]` (`id`, `layer`, `status`, `message`, `remedy`) and `stages[]`.

## 3. Start, check and stop

```sh
./consize up -detach        # preflight, start in the background, wait until healthy
./consize status            # running and healthy, pid, URL
./consize logs -f           # follow the log
./consize down              # graceful stop
```

`up` runs `doctor` first and refuses to start if anything fails (`-skip-doctor` overrides that). With `-detach` it starts the API and worker in the background, writes `consize.pid` and `consize.log` next to the config, and returns only when the API reports healthy, printing the URL. If the process exits first, you get the last log lines instead. Running `up -detach` again reports the running instance and changes nothing. Without `-detach`, `up` runs in the foreground; `Ctrl-C` stops it.

If the address is taken, `up` stops and tells you to choose another with `-addr`. `down` sends `SIGTERM` and waits for the worker to finish durable work; it never force-kills. If shutdown is slow it says so and exits non-zero, and you can check `consize logs` and retry. Restarting over the same state file resumes where it stopped.

Start the UI against the printed address:

```sh
cd ui && npm ci && CONSIZE_API_URL=http://127.0.0.1:8080 npm run dev
```

### Developer mode and accounts

`init` writes **developer mode**: nobody signs in, and Consize listens only on this machine. `init`, `up` and `doctor` say so. Do not use it on a shared computer.

To use accounts instead, you need PostgreSQL. Create two secrets, once, and keep them in your password manager:

```sh
openssl rand -base64 32     # the encryption key
openssl rand -hex 32        # an API token, used by first-run and scripts
```

Set the same values before every start:

```sh
./consize init -auth -force -kube-context docker-desktop
export CONSIZE_DATABASE_URL=...          # PostgreSQL
export CONSIZE_IDENTITY_SECRET_KEY=...   # the encryption key
export CONSIZE_ADMIN_TOKEN=...           # the API token
./consize doctor
./consize up -detach
./consize setup-token -config .consize/config.json
```

Then [create the first administrator](../reference/access.md#create-the-first-administrator). `up` and `first-run` remind you while there is none.

**Keep the encryption key.** If it is lost or replaced, two-factor codes stop working. `doctor` and `up` stop if the key does not match the database. The database backup does not contain it.

The bundled UI has no sign-in page yet, so with accounts on, use the API.

## 4. First discovery and evidence

```sh
./consize first-run
```

With the instance running, this runs real discovery against your cluster, then requests real evidence collection for up to three discovered resources, and reports where you stand:

| State | Meaning |
|---|---|
| `ready` | Evidence meets the quality gates for at least one resource. Open the UI to review recommendations. |
| `waiting_for_history` | Resources were found and evidence was collected, but Prometheus does not yet cover the configured window. **No recommendation is produced from weak evidence.** Rerun later. |
| `nothing_discovered` | Discovery finished with zero resources. The output lists what to check (namespace scope, RBAC). |
| `blocked` | Evidence collection failed. Run `consize doctor` and `consize logs`. |

`-json` gives the `consize.first-run/v1` document. With accounts on, set the API token variable named in the config. To run discovery and collection on a schedule instead, enable `discovery.enabled` and `collection.enabled` in the config (scheduled discovery requires the Kubernetes plugin).

## Optional: demo workload

To try Consize without touching real workloads, deploy the isolated `checkout-api` Deployment into its own namespace and scope discovery to it:

```sh
kubectl --context docker-desktop apply -f local-lab/k8s/demo-workload.yaml
./consize init -force -kube-context docker-desktop -namespaces consize-demo
```

It lives only in the `consize-demo` namespace and is never created automatically. Remove it completely with:

```sh
kubectl --context docker-desktop delete -f local-lab/k8s/demo-workload.yaml
```

`consize serve -demo` is different: it seeds synthetic data for design review only. Use a separate, disposable config and state path with it, never with a real cluster.

## Upgrade, backup, reset, rollback, uninstall

These are separate operations. None of them runs automatically.

| Goal | Steps | Notes |
|---|---|---|
| **Check** before upgrading | `consize storage status -state .consize/state.json` | Reports schema version and migration state. |
| **Back up** | `consize down`, then `consize storage backup -state .consize/state.json -backup backup.json` | Writes the file plus a `.sha256`. The state lock blocks a backup while the instance runs. |
| **Upgrade** | Back up, replace the binary, `consize doctor`, `consize up -detach` | The schema migrates on first start. There are no silent automatic upgrades. |
| **Roll back** | `consize down`, reinstall the previous binary, `consize storage restore -state .consize/state.json -backup backup.json`, `consize up -detach` | A newer schema cannot be read by an older binary, so restore the pre-upgrade backup. |
| **Reset** (development only) | `consize down`, then `consize storage reset -state .consize/state.json -confirm "ERASE LOCAL STATE"` | The previous file is archived, not deleted. Without the confirmation phrase nothing happens. |
| **Uninstall** | `consize down`, remove the binary, remove the demo workload if you deployed it | Consize never deletes your data directory. `.consize/` holds config, state, audit log and `consize.log`; delete it yourself when you no longer need it. |

PostgreSQL installs use `pg_dump` and `pg_restore` for backup and restore; see [Durable storage](../engineering/durable-storage.md).

## Troubleshooting

| Symptom | Layer | Likely cause and fix |
|---|---|---|
| `unknown field "x"` | config | Field name is wrong or from another version. Compare with the `init` output. |
| `configuration embeds credentials at: $.path` | secrets | Move the value to an environment variable and reference it. |
| `token environment variables are not set` | auth | Export the named variable before `up`. |
| `address ... is already in use` | network | Another process holds the port. Use `-addr 127.0.0.1:PORT`. |
| `already running (pid N)` | network | A detached instance exists. Use `status`, or `down` first. |
| `state store already owned` | storage | Another `serve`, `worker` or `discover` is using the same state file. Stop it first. |
| `storage schema is invalid` | storage | Corrupt or hand-edited state. Restore a backup. |
| `context "x" does not exist` | kubernetes | Pick a name from `kubectl config get-contexts`. |
| `kubernetes.context is unset` (warning) | kubernetes | Set it so actions cannot target the wrong cluster. |
| `forbidden from listing Deployments` | kubernetes | The identity lacks discovery permission. Start from `examples/rbac/kubernetes-discovery.yaml` (namespaced). Use the cluster-wide variant only if you intend all-namespace discovery. |
| `credentials ... were rejected` | kubernetes | Expired or wrong credentials. Log in again. |
| `Kubernetes API is unreachable` | kubernetes | Wrong endpoint, VPN or network. Check the context targets the intended cluster. |
| `Prometheus is unreachable` | prometheus | Wrong URL, or the port-forward is not running. |
| `... has no series` | prometheus | Scrape cAdvisor, or install kube-state-metrics. |
| `plugins cannot be registered` | plugins | Compatibility or capability binding. The message names the field. |
| `process exited before becoming ready` | any | The log tail is printed; fix that, then rerun `up`. |
| `waiting_for_history` | prometheus | Not an error. Prometheus does not yet hold the configured window. |
