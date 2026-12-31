package verification

import "time"

// Collection statuses classify what the metrics source returned for one
// observation, independently of how the evidence was then judged. Anything but
// CollectionValid can never count as a pass.
const (
	CollectionValid             = "valid"
	CollectionPluginUnavailable = "plugin_unavailable"
	CollectionQueryFailed       = "query_failed"
	CollectionMissingSeries     = "missing_series"
	CollectionPartial           = "partial"
	CollectionStale             = "stale"
)

// ValidCollectionStatus reports whether s is a known collection status.
func ValidCollectionStatus(s string) bool {
	switch s {
	case CollectionValid, CollectionPluginUnavailable, CollectionQueryFailed, CollectionMissingSeries, CollectionPartial, CollectionStale:
		return true
	}
	return false
}

// Slot numbers the query-step interval an observation falls in, counted from
// the start of the run. A run records at most one attempt per slot, so a
// duplicate delivery, a worker takeover that collects again, or a manual
// refresh in the same interval cannot add to a streak. ok is false for a time
// before the run started.
func (r Run) Slot(at time.Time) (slot int64, ok bool) {
	if r.QueryStep <= 0 || at.Before(r.StartedAt) {
		return 0, false
	}
	return int64(at.Sub(r.StartedAt) / r.QueryStep), true
}
