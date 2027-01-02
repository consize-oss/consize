package store

import (
	"context"
	"regexp"
	"slices"
)

// leaseNoise matches the events a worker records each time it takes a job and
// gives it back. They far outnumber the changes an operator wants to follow. An
// operator's own reconciliation or recovery ("operator_...") is kept.
const leaseNoise = `^Worker (.+ )?claimed phase |^Worker phase attempt finished: ([^o]|o[^p])`

var leaseNoisePattern = regexp.MustCompile(leaseNoise)

// ListJobTimeline returns up to limit of an action's events after an event ID,
// oldest first, without lease bookkeeping.
func (m *Memory) ListJobTimeline(_ context.Context, actionID, after int64, limit int) ([]ActionEvent, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var ids []int64
	for id, event := range m.actions {
		if event.ActionID == actionID && id > after && !leaseNoisePattern.MatchString(event.Message) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	out := make([]ActionEvent, 0, min(limit, len(ids)))
	for _, id := range ids[:min(limit, len(ids))] {
		out = append(out, clone(m.actions[id]))
	}
	return out, nil
}

// ListJobTimeline reads one action's page through its index.
func (p *Postgres) ListJobTimeline(ctx context.Context, actionID, after int64, limit int) ([]ActionEvent, error) {
	return listJSON[ActionEvent](ctx, p.pool, `SELECT payload FROM action_events WHERE action_id=$1 AND id>$2 AND COALESCE(payload->>'message','') !~ $3 ORDER BY id LIMIT $4`, actionID, after, leaseNoise, limit)
}
