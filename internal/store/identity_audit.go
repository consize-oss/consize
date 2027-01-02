package store

import (
	"context"
	"fmt"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/jackc/pgx/v5"
)

// recordIdentity writes one identity, access or approval event in the
// transaction that makes the change. If the event cannot be written the change
// is rolled back, so a security-critical change never succeeds without its
// record.
//
// The actor, correlation ID and request origin come from the context. With no
// actor the event names Consize itself. Callers pass identifiers, never names
// typed by a person, passwords, codes or tokens; the audit allowlist refuses
// anything else.
func (p *Postgres) recordIdentity(ctx context.Context, tx pgx.Tx, eventType, reason string, details map[string]any) error {
	spec, ok := audit.Lookup(eventType)
	if !ok {
		return fmt.Errorf("unknown identity audit event %q", eventType)
	}
	actor, ok := audit.ActorFromContext(ctx)
	if !ok {
		actor = audit.Actor{Type: audit.ActorConsize, ID: "consize"}
	}
	correlation := audit.CorrelationFromContext(ctx)
	if correlation == "" {
		id, err := newUUID()
		if err != nil {
			return err
		}
		correlation = "identity-" + id
	}
	event, err := spec.Event(audit.Occurrence{
		Actor: actor, CorrelationID: correlation, Reason: reason, Details: details,
		Origin: audit.OriginFromContext(ctx),
	}, p.identityNow())
	if err != nil {
		return err
	}
	if err := insertAuditEvent(ctx, tx, event); err != nil {
		return err
	}
	// Every path that records such a change owes the person a notice.
	if target, ok := details["target_user_id"].(string); ok && noticeEvents[eventType] {
		return queueNotice(ctx, tx, target, eventType)
	}
	return nil
}

// actedBy names the person in the context, or else the given user. It is for
// events where the person is acting before any session exists, such as
// accepting an invitation.
func actedBy(ctx context.Context, userID string) context.Context {
	if _, ok := audit.ActorFromContext(ctx); ok {
		return ctx
	}
	return audit.WithActor(ctx, audit.Actor{Type: audit.ActorPerson, ID: userID})
}

// withCorrelation gives an operation one correlation ID when the request did
// not bring one, so every event the operation writes can be found together.
func withCorrelation(ctx context.Context) context.Context {
	if audit.CorrelationFromContext(ctx) != "" {
		return ctx
	}
	id, err := newUUID()
	if err != nil {
		return ctx
	}
	return audit.WithCorrelation(ctx, "identity-"+id)
}
