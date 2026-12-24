# ADR-0003: Preserve limits during built-in headroom recommendations

Status: accepted for the OSS MVP implementation (CON-25).

The built-in algorithm reduces resource requests using qualified usage and bounded retained headroom. It must not infer a safe limit from a request percentile or apportion a workload change across unequal containers.

The default `preserve` strategy leaves every existing limit unchanged and preserves an absent limit. `require_limit` uses the same preservation behavior but withholds a proposal when the target has no explicit compatible limit. An explicit zero limit or request above limit is invalid.

Limit changes are rejected by the Kubernetes rightsizing capability. Proportional or percentile-derived limit changes would need a separate supported strategy and safety validation; they are not silently approximated here.

This preserves the existing conservative memory behavior and applies it equally to CPU. It also means lowering CPU requests does not raise a CPU limit and memory headroom is not evidence that a lower memory limit is safe. QoS and HPA/VPA checks remain mandatory in action preflight even when a recommendation is actionable.

Each proposal records the selected strategy and exact target quantities. Missing-limit, unchanged-limit, request/limit-conflict and exact-container apply/rollback tests establish this decision's behavior.
