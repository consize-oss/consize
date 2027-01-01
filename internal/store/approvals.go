package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/policy"
)

// An approval is one person's request for a change and another person's decision
// on exactly that change (CON-97). The store guarantees that the two differ and
// that only one decision is accepted. Whether a caller may request or decide at
// all is a permission check that belongs to the caller of these methods.

const (
	ApprovalPending   = "pending"
	ApprovalApproved  = "approved"
	ApprovalRejected  = "rejected"
	ApprovalCancelled = "cancelled"
	ApprovalExpired   = "expired"
	// ApprovalStale means the change or its inputs moved after the request.
	ApprovalStale = "stale"

	// MaxApprovalLifetime bounds how long a request may wait and stay usable.
	MaxApprovalLifetime = 7 * 24 * time.Hour
	maxApprovalReason   = 2000
)

var (
	ErrApprovalInvalid   = errors.New("invalid approval request")
	ErrSelfApproval      = errors.New("you cannot decide your own request")
	ErrApprovalOpen      = errors.New("another change for this recommendation is awaiting approval")
	ErrApprovalDecided   = errors.New("this request has already been decided")
	ErrApprovalStale     = errors.New("the proposed change is out of date, review it again")
	ErrApprovalExpired   = errors.New("this approval request has expired")
	ErrApprovalCancelled = errors.New("this approval request was cancelled")
)

type ApprovalDecision struct {
	By      string    `json:"by"`
	At      time.Time `json:"at"`
	Approve bool      `json:"approve"`
	Reason  string    `json:"reason,omitempty"`
}

type Approval struct {
	ID               string `json:"id"`
	Status           string `json:"status"`
	RecommendationID int64  `json:"recommendation_id"`
	ResourceID       string `json:"resource_id"`
	Environment      string `json:"environment"`
	// ResourceFingerprint, PlanDigest and the policy decision are what was shown
	// to the approver. ChangeDigest covers all of them.
	ResourceFingerprint string          `json:"resource_fingerprint"`
	PlanDigest          string          `json:"plan_digest"`
	Policy              policy.Decision `json:"policy"`
	ChangeDigest        string          `json:"change_digest"`
	// EvidenceID refers to what the recommendation was based on.
	EvidenceID string            `json:"evidence_id,omitempty"`
	Requester  string            `json:"requester"`
	CreatedAt  time.Time         `json:"created_at"`
	UpdatedAt  time.Time         `json:"updated_at"`
	ExpiresAt  time.Time         `json:"expires_at"`
	Decision   *ApprovalDecision `json:"decision,omitempty"`
}

// ApprovalVerdict is a decision being submitted. ChangeDigest must name the
// change the approver was shown.
type ApprovalVerdict struct {
	By, ChangeDigest, Reason string
	Approve                  bool
}

type ApprovalStore interface {
	// CreateApproval returns the existing request when the same person already
	// has one pending for the same change.
	CreateApproval(context.Context, Approval) (Approval, error)
	GetApproval(context.Context, string) (Approval, error)
	// ListApprovals lists newest first.
	ListApprovals(ctx context.Context, limit int) ([]Approval, error)
	DecideApproval(ctx context.Context, id string, verdict ApprovalVerdict) (Approval, error)
	CancelApproval(ctx context.Context, id, by string) (Approval, error)
	// InvalidateApproval marks a pending or approved request stale.
	InvalidateApproval(ctx context.Context, id, by string) (Approval, error)
}

// Permits reports why this approval does not allow dispatching a change now.
func (a Approval) Permits(changeDigest string, now time.Time) error {
	switch a = a.at(now); a.Status {
	case ApprovalApproved:
	case ApprovalExpired:
		return ErrApprovalExpired
	case ApprovalCancelled:
		return ErrApprovalCancelled
	case ApprovalStale:
		return ErrApprovalStale
	default:
		return errors.New("the change has not been approved")
	}
	if a.Decision == nil || !a.Decision.Approve || samePerson(a.Decision.By, a.Requester) {
		return ErrSelfApproval
	}
	if changeDigest != a.ChangeDigest {
		return ErrApprovalStale
	}
	return nil
}

// at applies expiry, which takes effect without a write.
func (a Approval) at(now time.Time) Approval {
	if (a.Status == ApprovalPending || a.Status == ApprovalApproved) && !now.Before(a.ExpiresAt) {
		a.Status = ApprovalExpired
	}
	return a
}

// samePerson ignores case and surrounding space, so a differently written
// subject cannot pass as a second person.
func samePerson(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func validActor(actor string) bool {
	return strings.TrimSpace(actor) != "" && len(actor) <= 256
}

// ChangeDigest identifies the exact change a decision applies to.
func ChangeDigest(a Approval) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"approval-change-v1",
		strconv.FormatInt(a.RecommendationID, 10), a.ResourceID, a.Environment,
		a.ResourceFingerprint, a.PlanDigest, a.Policy.PolicyID, a.Policy.ConfigDigest, a.EvidenceID}, "\x00")))
	return hex.EncodeToString(sum[:])
}

func prepareApproval(a Approval, now time.Time) (Approval, error) {
	if !validActor(a.Requester) || a.RecommendationID <= 0 || a.ResourceID == "" || a.ResourceFingerprint == "" || a.PlanDigest == "" ||
		!a.ExpiresAt.After(now) || a.ExpiresAt.Sub(now) > MaxApprovalLifetime {
		return Approval{}, ErrApprovalInvalid
	}
	a.ID = uuid.NewString()
	a.Status, a.Decision = ApprovalPending, nil
	a.ChangeDigest = ChangeDigest(a)
	a.CreatedAt, a.UpdatedAt, a.ExpiresAt = now, now, a.ExpiresAt.UTC()
	return a, nil
}

// reuseApproval decides what an existing pending request means for a new one.
// It returns the request to expire first, if the old one has run out.
func reuseApproval(open, next Approval, now time.Time) (reuse bool, expired *Approval, err error) {
	if current := open.at(now); current.Status == ApprovalExpired {
		current.UpdatedAt = now
		return false, &current, nil
	}
	if open.ChangeDigest == next.ChangeDigest && samePerson(open.Requester, next.Requester) {
		return true, nil, nil
	}
	return false, nil, ErrApprovalOpen
}

// closedError explains why a request can no longer be acted on.
func closedError(a Approval) error {
	switch a.Status {
	case ApprovalExpired:
		return ErrApprovalExpired
	case ApprovalCancelled:
		return ErrApprovalCancelled
	case ApprovalStale:
		return ErrApprovalStale
	}
	return ErrApprovalDecided
}

// The transitions below return the new record, or an error and no change.

func decideApproval(a Approval, v ApprovalVerdict, now time.Time) (Approval, error) {
	reason := strings.TrimSpace(v.Reason)
	if !validActor(v.By) || len(reason) > maxApprovalReason || !v.Approve && reason == "" {
		return Approval{}, ErrApprovalInvalid
	}
	if samePerson(v.By, a.Requester) {
		return Approval{}, ErrSelfApproval
	}
	if a = a.at(now); a.Status != ApprovalPending {
		return Approval{}, closedError(a)
	}
	if v.ChangeDigest != a.ChangeDigest {
		return Approval{}, ErrApprovalStale
	}
	a.Status = ApprovalRejected
	if v.Approve {
		a.Status = ApprovalApproved
	}
	a.Decision = &ApprovalDecision{By: v.By, At: now, Approve: v.Approve, Reason: reason}
	a.UpdatedAt = now
	return a, nil
}

func cancelApproval(a Approval, by string, now time.Time) (Approval, error) {
	if !validActor(by) || !samePerson(by, a.Requester) {
		return Approval{}, ErrApprovalInvalid
	}
	if a = a.at(now); a.Status != ApprovalPending {
		return Approval{}, closedError(a)
	}
	a.Status, a.UpdatedAt = ApprovalCancelled, now
	return a, nil
}

func invalidateApproval(a Approval, by string, now time.Time) (Approval, error) {
	if !validActor(by) {
		return Approval{}, ErrApprovalInvalid
	}
	if a = a.at(now); a.Status != ApprovalPending && a.Status != ApprovalApproved {
		return Approval{}, closedError(a)
	}
	a.Status, a.UpdatedAt = ApprovalStale, now
	return a, nil
}

// approvalEvent records a request, decision or refusal, naming the person who
// acted and the person who asked. A refused self-decision passes denied.
func approvalEvent(a Approval, actor, previous string, now time.Time, denied bool) audit.Event {
	state, result, kind, severity := a.Status, audit.ResultSucceeded, audit.KindCommand, audit.SeverityInfo
	switch a.Status {
	case ApprovalPending:
		state, result = "requested", audit.ResultPending
	case ApprovalApproved:
		result, kind = audit.ResultAllowed, audit.KindDecision
	case ApprovalRejected:
		result, kind = audit.ResultDenied, audit.KindDecision
	}
	id := fmt.Sprintf("approval-%s-%s", a.ID, state)
	if denied {
		state, result, kind, severity = "self_decision_refused", audit.ResultDenied, audit.KindDecision, audit.SeverityWarning
		id = fmt.Sprintf("approval-%s-%s-%d", a.ID, state, now.UnixNano())
	}
	return audit.Event{ID: id, IdempotencyKey: id, Type: "authorization.approval." + state, Family: audit.FamilyAuthorization, Kind: kind,
		SchemaVersion: audit.SchemaVersion, Timestamp: now, RecordedAt: now, Actor: audit.Actor{Type: "user", ID: actor},
		Source: "approvals", Resource: &audit.ResourceRef{ID: a.ResourceID}, CorrelationID: a.ID,
		Workflow: audit.WorkflowRefs{RecommendationID: strconv.FormatInt(a.RecommendationID, 10), AuthorizationID: a.ID},
		Result:   result, Severity: severity, Visibility: audit.VisibilitySummary, ReasonCode: "approval_" + state,
		Summary: "Change approval " + strings.ReplaceAll(state, "_", " "),
		Details: map[string]any{"status": a.Status, "previous_status": previous, "digest": a.ChangeDigest, "requested_by": a.Requester}}
}

func newestApprovals(all []Approval, limit int, now time.Time) []Approval {
	for i := range all {
		all[i] = all[i].at(now)
	}
	slices.SortFunc(all, func(a, b Approval) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return all[:min(len(all), collectionLimit(limit))]
}

func validateStoredApproval(a Approval) error {
	decided := a.Status == ApprovalApproved || a.Status == ApprovalRejected
	if a.ID == "" || !validActor(a.Requester) || a.ResourceID == "" || a.CreatedAt.IsZero() || a.ExpiresAt.IsZero() ||
		a.ChangeDigest != ChangeDigest(a) ||
		!slices.Contains([]string{ApprovalPending, ApprovalApproved, ApprovalRejected, ApprovalCancelled, ApprovalExpired, ApprovalStale}, a.Status) ||
		decided && (a.Decision == nil || samePerson(a.Decision.By, a.Requester)) {
		return ErrApprovalInvalid
	}
	return nil
}

// Memory and file-backed stores.

// writeApprovalsLocked stores records and their audit events together.
func (m *Memory) writeApprovalsLocked(records []Approval, events []audit.Event) error {
	priors := map[string]Approval{}
	for _, event := range events {
		if err := event.Validate(); err != nil {
			return err
		}
	}
	for _, event := range events {
		m.recordRecommendationLocked(event)
	}
	for _, a := range records {
		if prior, ok := m.approvals[a.ID]; ok {
			priors[a.ID] = prior
		}
		m.approvals[a.ID] = clone(a)
	}
	if err := m.persistLocked(); err != nil {
		for _, a := range records {
			if prior, ok := priors[a.ID]; ok {
				m.approvals[a.ID] = prior
			} else {
				delete(m.approvals, a.ID)
			}
		}
		m.forgetAuditLocked(events)
		return err
	}
	return nil
}

func (m *Memory) lockApprovals(ctx context.Context) error {
	m.mu.Lock()
	if err := errors.Join(ctx.Err(), m.poison); err != nil {
		m.mu.Unlock()
		return err
	}
	return nil
}

func (m *Memory) CreateApproval(ctx context.Context, a Approval) (Approval, error) {
	if err := m.lockApprovals(ctx); err != nil {
		return Approval{}, err
	}
	defer m.mu.Unlock()
	now := m.now().UTC()
	a, err := prepareApproval(a, now)
	if err != nil {
		return Approval{}, err
	}
	records, events := []Approval{a}, []audit.Event{approvalEvent(a, a.Requester, "", now, false)}
	for _, open := range m.approvals {
		if open.RecommendationID != a.RecommendationID || open.Status != ApprovalPending {
			continue
		}
		reuse, expired, err := reuseApproval(open, a, now)
		if err != nil {
			return Approval{}, err
		}
		if reuse {
			return clone(open), nil
		}
		records = append(records, *expired)
		events = append(events, approvalEvent(*expired, a.Requester, ApprovalPending, now, false))
	}
	if err := m.writeApprovalsLocked(records, events); err != nil {
		return Approval{}, err
	}
	return clone(a), nil
}

func (m *Memory) GetApproval(ctx context.Context, id string) (Approval, error) {
	if err := m.lockApprovals(ctx); err != nil {
		return Approval{}, err
	}
	defer m.mu.Unlock()
	a, ok := m.approvals[id]
	if !ok {
		return Approval{}, ErrNotFound
	}
	return clone(a.at(m.now().UTC())), nil
}

func (m *Memory) ListApprovals(ctx context.Context, limit int) ([]Approval, error) {
	if err := m.lockApprovals(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	all := make([]Approval, 0, len(m.approvals))
	for _, a := range m.approvals {
		all = append(all, a)
	}
	return clone(newestApprovals(all, limit, m.now().UTC())), nil
}

func (m *Memory) changeApproval(ctx context.Context, id, actor string, change func(Approval, time.Time) (Approval, error)) (Approval, error) {
	if err := m.lockApprovals(ctx); err != nil {
		return Approval{}, err
	}
	defer m.mu.Unlock()
	stored, ok := m.approvals[id]
	if !ok {
		return Approval{}, ErrNotFound
	}
	now := m.now().UTC()
	next, err := change(stored, now)
	if errors.Is(err, ErrSelfApproval) {
		if auditErr := m.writeApprovalsLocked(nil, []audit.Event{approvalEvent(stored, actor, stored.Status, now, true)}); auditErr != nil {
			return Approval{}, errors.Join(err, auditErr)
		}
	}
	if err != nil {
		return Approval{}, err
	}
	if err := m.writeApprovalsLocked([]Approval{next}, []audit.Event{approvalEvent(next, actor, stored.Status, now, false)}); err != nil {
		return Approval{}, err
	}
	return clone(next), nil
}

func (m *Memory) DecideApproval(ctx context.Context, id string, v ApprovalVerdict) (Approval, error) {
	return m.changeApproval(ctx, id, v.By, func(a Approval, now time.Time) (Approval, error) { return decideApproval(a, v, now) })
}

func (m *Memory) CancelApproval(ctx context.Context, id, by string) (Approval, error) {
	return m.changeApproval(ctx, id, by, func(a Approval, now time.Time) (Approval, error) { return cancelApproval(a, by, now) })
}

func (m *Memory) InvalidateApproval(ctx context.Context, id, by string) (Approval, error) {
	return m.changeApproval(ctx, id, by, func(a Approval, now time.Time) (Approval, error) { return invalidateApproval(a, by, now) })
}
