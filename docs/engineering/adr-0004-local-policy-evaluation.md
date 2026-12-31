# ADR 0004: Local policy evaluation

## Status

Accepted for CON-30.

## Decision

Policy is a small typed JSON vocabulary loaded from a local file, evaluated in process with no external calls.

- Every matching rule applies. Deny wins, only `allow` grants permission, and constraints combine to the strictest value. File order has no effect, so there are no priorities to reason about.
- Unknown metadata never satisfies a permissive rule. Unknown environment or owner cannot be overridden by approval.
- A decision records the configuration digest, evaluator version and input digest. Dispatch re-evaluates and refuses a decision whose digests no longer match.
- Without a policy file the built-in `oss-foundation-v1` behaviour applies. A configured file that cannot be loaded is an error, never a fallback.

## Alternatives

A general expression language or OPA would allow richer rules at the cost of a larger trust surface and decisions that are harder to explain. Neither is needed for the current vocabulary.

## Consequences

Approvals pending across a policy change must be repeated. Raising `EvaluatorVersion` has the same effect. A rule that needs a new condition needs a schema change.
