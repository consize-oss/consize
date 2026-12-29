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
