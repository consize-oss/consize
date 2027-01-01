package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/pkg/resource"
	"github.com/jackc/pgx/v5"
)

// Stable reason codes for lifecycle changes made by the store.
const (
	ReasonExpiredAge       = "expired_age"
	ReasonResourceChanged  = "resource_changed"
	ReasonResourceDeleted  = "resource_deleted"
	ReasonBindingInvalid   = "binding_invalid"
	ReasonSupersededInputs = "superseded_by_new_inputs"
)

func withRecommendationDefaults(rec Recommendation, now time.Time) Recommendation {
	rec.SchemaVersion, rec.Status, rec.CreatedAt, rec.UpdatedAt = ContractVersion, RecommendationPending, now, now
	// A producer cannot create a proposal that is already reviewed.
	rec.Review = nil
	if rec.AlgorithmVersion == "" {
		rec.AlgorithmVersion = "1"
	}
	if rec.RecommendationType == "" {
		rec.RecommendationType = rec.ActionType
	}
	if rec.Current == nil {
		rec.Current = map[string]any{}
	}
	if rec.Proposed == nil {
		rec.Proposed = map[string]any{}
	}
	if rec.Parameters == nil {
		rec.Parameters = map[string]any{}
	}
	if rec.SavingsEstimate.Classification == "" {
		rec.SavingsEstimate = SavingsEstimate{Classification: SavingsEstimated, AmountMonthly: rec.EstimatedSavingsMonthly, CalculatedAt: now}
	}
	return rec
}

// StaleReason says why an unapproved proposal can no longer be acted on. Once a
// proposal is approved, its action workflow owns it and rechecks before dispatch.
func StaleReason(rec Recommendation, res resource.Resource, maxAge time.Duration, now time.Time) string {
	if rec.Status != RecommendationPending && rec.Status != RecommendationPlanned {
		return ""
	}
	if !rec.ExpiresAt.IsZero() && !rec.ExpiresAt.After(now) {
		return ReasonExpiredAge
	}
	// Records written before expiry was stamped age out from their creation time.
	if rec.ExpiresAt.IsZero() && maxAge > 0 && !rec.CreatedAt.Add(maxAge).After(now) {
		return ReasonExpiredAge
	}
	if res.LifecycleState == resource.LifecycleDeleted {
		return ReasonResourceDeleted
	}
	if err := ValidateRecommendationResource(rec, res); errors.Is(err, resource.ErrStaleObservation) {
		return ReasonResourceChanged
	} else if err != nil {
		return ReasonBindingInvalid
	}
	return ""
}

// unboundMatch applies the one-active-proposal rule to producers that do not bind
// their inputs. A proposal that names no target resource cannot be compared, so
// it stays a separate record. It never revokes an approval: only pending and
// planned records can be reused or replaced.
func unboundMatch(rec, prior Recommendation, now time.Time) (duplicate, replacement bool) {
	if kind, _ := rec.Proposed["resource"].(string); kind == "" {
		return false, false
	}
	if prior.Status != RecommendationPending && prior.Status != RecommendationPlanned {
		return false, false
	}
	if prior.ResourceID != rec.ResourceID || prior.AlgorithmID != rec.AlgorithmID || prior.PluginID != rec.PluginID ||
		prior.RecommendationType != rec.RecommendationType || prior.ActionType != rec.ActionType || targetOf(prior) != targetOf(rec) {
		return false, false
	}
	if binding, err := bindingOf(prior); err != nil || binding != nil {
		return false, false
	}
	if !prior.ExpiresAt.IsZero() && !prior.ExpiresAt.After(now) {
		return false, true
	}
	same := prior.AlgorithmVersion == rec.AlgorithmVersion && prior.Confidence == rec.Confidence && prior.Risk == rec.Risk &&
		canonical(prior.Current) == canonical(rec.Current) && canonical(prior.Proposed) == canonical(rec.Proposed) &&
		canonical(prior.Parameters) == canonical(rec.Parameters)
	return same, true
}

func targetOf(rec Recommendation) string {
	return canonical([]any{rec.Proposed["resource"], rec.Proposed["container"]})
}

func canonical(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(raw)
}

func matchRecommendation(rec, prior Recommendation, now time.Time) (duplicate, replacement bool, err error) {
	binding, err := bindingOf(rec)
	if err != nil {
		return false, false, err
	}
	if binding != nil {
		return boundRecommendationMatch(rec, prior, now)
	}
	duplicate, replacement = unboundMatch(rec, prior, now)
	return duplicate, replacement, nil
}

var recommendationEvents = map[RecommendationStatus]struct {
	name, summary string
	kind          audit.Kind
	result        audit.Result
	visibility    audit.Visibility
}{
	RecommendationPending:            {"generated", "Recommendation generated", audit.KindDecision, audit.ResultSucceeded, audit.VisibilitySummary},
	RecommendationPlanned:            {"planned", "Recommendation planned", audit.KindObservation, audit.ResultSucceeded, audit.VisibilityDetail},
	RecommendationApproved:           {"accepted", "Recommendation accepted", audit.KindDecision, audit.ResultAllowed, audit.VisibilitySummary},
	RecommendationExecuting:          {"executing", "Recommendation is being applied", audit.KindObservation, audit.ResultPending, audit.VisibilityDetail},
	RecommendationVerified:           {"verified", "Recommendation passed verification", audit.KindOutcome, audit.ResultSucceeded, audit.VisibilitySummary},
	RecommendationRejected:           {"rejected", "Recommendation rejected", audit.KindDecision, audit.ResultDenied, audit.VisibilitySummary},
	RecommendationExpired:            {"expired", "Recommendation expired", audit.KindOutcome, audit.ResultSucceeded, audit.VisibilitySummary},
	RecommendationSuperseded:         {"superseded", "Recommendation replaced by a newer proposal", audit.KindOutcome, audit.ResultSucceeded, audit.VisibilitySummary},
	RecommendationFailed:             {"failed", "Recommendation failed", audit.KindOutcome, audit.ResultFailed, audit.VisibilitySummary},
	RecommendationRolledBack:         {"rolled_back", "Recommendation rolled back", audit.KindOutcome, audit.ResultSucceeded, audit.VisibilitySummary},
	RecommendationManualIntervention: {"manual_intervention", "Recommendation needs manual intervention", audit.KindOutcome, audit.ResultFailed, audit.VisibilitySummary},
}

// recommendationAudit describes one status change. Stores write it in the same
// transaction as the change. Free-text reasons stay on the record.
func recommendationAudit(ctx context.Context, rec Recommendation, previous RecommendationStatus, code string, now time.Time) audit.Event {
	meta := recommendationEvents[rec.Status]
	recID := strconv.FormatInt(rec.ID, 10)
	id := fmt.Sprintf("recommendation-%s-%s-%d", recID, rec.Status, now.UnixNano())
	correlation := audit.CorrelationFromContext(ctx)
	if correlation == "" {
		correlation = "recommendation-" + recID
	}
	if code == "" {
		code = "recommendation_" + meta.name
	}
	actor, ok := audit.ActorFromContext(ctx)
	if !ok {
		actor = audit.Actor{Type: "service", ID: "consize"}
	}
	details := map[string]any{"status": string(rec.Status)}
	if previous != "" {
		details["previous_status"] = string(previous)
	}
	if rec.RiskAssessment != nil && previous == "" {
		details["version"] = rec.RiskAssessment.Version
	}
	return audit.Event{
		ID: id, IdempotencyKey: id, Type: "recommendation." + meta.name, Family: audit.FamilyRecommendation, Kind: meta.kind,
		SchemaVersion: audit.SchemaVersion, Timestamp: now, RecordedAt: now,
		Actor: actor, Source: "recommendation-store",
		Resource: &audit.ResourceRef{ID: rec.ResourceID}, CorrelationID: correlation,
		Workflow: audit.WorkflowRefs{RecommendationID: recID, PluginID: rec.PluginID},
		Result:   meta.result, Severity: audit.SeverityInfo, Visibility: meta.visibility,
		ReasonCode: code, Summary: meta.summary, Details: details,
	}
}

func (m *Memory) recordRecommendationLocked(event audit.Event) {
	m.auditEvents[event.ID] = clone(event)
	m.auditIdempotencyIndex[event.IdempotencyKey] = event.ID
}

func (m *Memory) forgetAuditLocked(events []audit.Event) {
	for _, event := range events {
		delete(m.auditEvents, event.ID)
		delete(m.auditIdempotencyIndex, event.IdempotencyKey)
	}
}

func (m *Memory) ExpireStaleRecommendations(ctx context.Context, maxAge time.Duration) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.poison != nil {
		return 0, m.poison
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	now := m.now().UTC()
	ids := make([]int64, 0, len(m.recs))
	for id := range m.recs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	prior := map[int64]Recommendation{}
	events := []audit.Event{}
	for _, id := range ids {
		rec := m.recs[id]
		reason := StaleReason(rec, m.resources[rec.ResourceID], maxAge, now)
		if reason == "" {
			continue
		}
		prior[id] = rec
		previous := rec.Status
		rec.Status, rec.StatusReason, rec.UpdatedAt = RecommendationExpired, reason, now
		m.recs[id] = rec
		event := recommendationAudit(ctx, rec, previous, reason, now)
		m.recordRecommendationLocked(event)
		events = append(events, event)
	}
	if len(prior) == 0 {
		return 0, nil
	}
	if err := m.persistLocked(); err != nil {
		for id, rec := range prior {
			m.recs[id] = rec
		}
		m.forgetAuditLocked(events)
		return 0, err
	}
	return len(prior), nil
}

// ExpireStaleRecommendations checks and changes each record under its row lock,
// so a concurrent approval cannot be overwritten.
func (p *Postgres) ExpireStaleRecommendations(ctx context.Context, maxAge time.Duration) (int, error) {
	rows, err := p.pool.Query(ctx, `SELECT id FROM recommendations WHERE status IN ('pending','planned') ORDER BY id`)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	expired := 0
	for _, id := range ids {
		changed, err := p.expireOne(ctx, id, maxAge)
		if err != nil {
			return expired, err
		}
		if changed {
			expired++
		}
	}
	return expired, nil
}

func (p *Postgres) expireOne(ctx context.Context, id int64, maxAge time.Duration) (bool, error) {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	rec, err := getJSONTx[Recommendation](ctx, tx, nil, `SELECT payload FROM recommendations WHERE id=$1 FOR UPDATE`, id)
	if err != nil {
		return false, err
	}
	res, err := getJSONTx[resource.Resource](ctx, tx, nil, `SELECT payload FROM resources WHERE id=$1`, rec.ResourceID)
	if err != nil {
		return false, err
	}
	now := p.now().UTC()
	reason := StaleReason(rec, res, maxAge, now)
	if reason == "" {
		return false, nil
	}
	previous := rec.Status
	rec.Status, rec.StatusReason, rec.UpdatedAt = RecommendationExpired, reason, now
	payload, err := marshal(rec)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE recommendations SET status=$2,payload=$3,updated_at=$4 WHERE id=$1`, id, rec.Status, payload, now); err != nil {
		return false, err
	}
	if err := insertAuditEvent(ctx, tx, recommendationAudit(ctx, rec, previous, reason, now)); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// jobRecommendationAudit links a worker-driven status change to its action step.
func jobRecommendationAudit(rec Recommendation, previous RecommendationStatus, job Job, correlationID, causationID string, now time.Time) audit.Event {
	event := recommendationAudit(audit.WithCorrelation(context.Background(), correlationID), rec, previous, "", now)
	event.CausationID = causationID
	event.Actor = audit.Actor{Type: "actor", ID: job.Actor}
	event.Workflow.ActionID = strconv.FormatInt(job.ActionID, 10)
	return event
}

const latestActionEventSQL = `SELECT id FROM audit_events WHERE correlation_id=$1 AND event_type NOT LIKE 'recommendation.%' ORDER BY recorded_at DESC,id DESC LIMIT 1`

// latestActionEvent skips recommendation records so an action's causation chain
// keeps pointing at the preceding action step.
func latestActionEvent(events map[string]audit.Event, correlationID string) string {
	previousID := ""
	for id, candidate := range events {
		if candidate.CorrelationID != correlationID || strings.HasPrefix(candidate.Type, "recommendation.") {
			continue
		}
		if previousID == "" || candidate.RecordedAt.After(events[previousID].RecordedAt) || (candidate.RecordedAt.Equal(events[previousID].RecordedAt) && id > previousID) {
			previousID = id
		}
	}
	return previousID
}
