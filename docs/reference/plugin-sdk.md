# Plugin SDK

The public Go SDK is the set of packages under `github.com/consize-oss/consize/pkg/plugin`,
`pkg/resource`, and `pkg/evidence`. Plugin projects can use the runtime protocol
through `pkg/plugin/marketplace`. These are the supported author-facing packages;
packages under `internal/` are implementation details and are not part of the SDK.

## Start a plugin project

Use `pluginctl init` to create a starter in a new directory:

```sh
go run ./cmd/pluginctl init \
  --dir ./my-metrics-plugin \
  --module github.com/acme/my-metrics-plugin \
  --id acme.metrics
cd my-metrics-plugin
go mod tidy
go test ./...
```

The generated plugin intentionally reports not-ready and does not return made-up
measurements. Connect and test a real source before publishing or enabling it. The
starter includes a manifest, executable protocol entry point, and common contract
test. Add capability tests with `pkg/plugin/contracttest` and fixture inputs that
cannot mutate live infrastructure.

## Contract tests

`contracttest.Test` checks plugin identity, strict runtime manifest validity,
health status, and the supplied discovery, metrics, action-plan, or recommendation
behavior. Supply callbacks only for implemented capabilities. Recommendation
checks accept actionable proposals and explicit `no_op`, `blocked`, and
`insufficient_evidence` results. Additional helpers check lifecycle order,
cancellation and expired deadlines, idempotent results, rejected invalid inputs,
error redaction, and structured-log redaction. Test executions must use isolated
fixtures; the harness never approves production writes or replaces a host runtime
integration test. Run `go test -v ./...` for a readable subtest report in local
development and CI.

Action plugins must also pass `contracttest.CheckProviderIdentities`, for any
provider. A connection reads with its read identity and writes with a separately
configured write identity; without one it refuses to dispatch. A provider refusal
is returned as a `RuntimeError` that `plugin.ProviderDenied` recognizes, naming
the identity, after exactly one write attempt. For AWS that means a read-only
discovery and metrics role plus a role limited to exact actions and ARNs; for a
database, an account limited to the required metrics or metadata plus one limited
to the target objects. Consize ships only the Kubernetes implementation.

`pkg/plugin/safelog.Fields` returns a detached, bounded map for structured logs.
It redacts common credential keys recursively and drops unknown Go values without
calling custom string or JSON methods. Do not pass raw request bodies, provider
errors, or secret values to a logger; redaction is a backstop, not authorization to
log arbitrary input.

An external fixture module at `testdata/plugin-sdk-fixture` compiles and runs the
author-facing harness while importing only public Consize packages. It uses a
local module replacement for repository CI; external plugins must depend on a
published Consize module release.

## Compatibility

| Surface | Current contract | Compatibility rule |
| --- | --- | --- |
| Go toolchain | Go 1.26 or later | SDK source may use features available in the declared minimum |
| Plugin runtime SDK | `1.0.0` | Manifest `sdk_range`; incompatible plugins do not activate |
| Consize core | `0.3.0-alpha` | Manifest `core_range`; use an explicit bounded range |
| Capability contracts | Major `1` | Capability versions are independent; major changes require a new major |
| Configuration | Declared by `configuration_version` | Increment when persisted configuration meaning or shape changes |
| Wire protocol | Protocol version `1` | Additive fields are allowed; incompatible wire changes require a new protocol version |

The manifest schema is `pkg/plugin/schema/plugin-manifest.schema.json`. Runtime
validation in `plugin.ValidateRuntimeManifest` is authoritative: schema validation
does not replace semantic compatibility or cross-field checks.

### Change policy

Within SDK major 1, preserve existing exported names and wire meanings. Additive
optional fields and new capability interfaces are preferred. Deprecate an API in
release notes before removal and provide a migration path. A breaking SDK or
capability change increments its major version; a breaking wire change increments
the protocol version. Update the schema, compatibility table, external fixture,
examples, and changelog in the same change. Core and SDK versions are separate:
plugin authors must declare both ranges.

## Manage installed versions

Installing a plugin does not run it. To have the runtime follow the active
version, add an entry to the runtime configuration with the install root and
plugin ID in place of `directory`. Both paths must be absolute.

```json
{"external_plugins": [{"root": "/var/lib/consize/plugins", "plugin_id": "acme.metrics", "public_key_path": "/etc/consize/publisher.pub", "config": {}}]}
```

Then activate an installed version. The install root, publisher key and plugin
configuration are read from that file, so activation checks what the runtime
will use. Run it where the plugin can reach the same services as the runtime.

```sh
go run ./cmd/pluginctl activate --runtime-config /etc/consize/consize.json \
  --id acme.metrics --version 1.1.0
```

The first activation, and one that changes permissions or publisher key, asks
for review; repeat it with the printed `--approve` digest. See
[plugin distribution](plugin-distribution.md).

Activation verifies the signature and digest, then runs the plugin's handshake
and health check. If any step fails, the current version stays active. `rollback`
takes the same `--runtime-config`. `disable` works while another command is
running, and an activation that was in progress is then refused.

| Command | Effect |
| --- | --- |
| `pluginctl status` | Show the active and previous versions and their source, digest and signer. |
| `pluginctl rollback` | Return to the previous version after the same checks. |
| `pluginctl disable` | Stop new changes and baselines. Inspection and rollback of changes already made keep working. `activate` enables it again. |
| `pluginctl disable --all` | Stop every call, for a compromised plugin. Unfinished changes need operator recovery after you re-enable it. |
| `pluginctl remove` | Retire one installed version. The active and previous versions require `disable` first. |
| `pluginctl remove --purge` | Delete its files. Changes made by that release can no longer be rolled back. |

After purging the active version, remove its `external_plugins` entry or activate
another version before restarting.

Activation accepts a `healthy` plugin, or a `degraded` one that does not report
itself as not ready.

Activating an older version, or one that is not `MAJOR.MINOR.PATCH`, requires
`--allow-downgrade`.

A version switch takes effect when the runtime restarts. A change already in
progress is inspected and rolled back with the release that made it, including a
removed one. `disable` applies to running processes on their next call. A queued
change that has not started is cancelled.

### Rotate a publisher key

Set `public_key_path` to the new key, list the old one in
`previous_public_key_paths`, activate a version signed with the new key, and
restart.

```json
{"public_key_path": "/etc/consize/publisher-2.pub", "previous_public_key_paths": ["/etc/consize/publisher-1.pub"]}
```

An earlier key only lets the runtime inspect and roll back a change made by the
exact release it signed. It cannot start new work, and `pluginctl rollback` does
not return to a release signed with it. Keep the old key listed until those
changes are finished. Leave out a compromised key; jobs that need it then stop
for manual intervention.
