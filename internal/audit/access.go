package audit

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Actor types. A person is always recorded by stable user ID. The display value
// is a separate label, so renaming someone does not break their history.
const (
	ActorPerson            = "user"
	ActorServiceCredential = "service_credential"
	ActorOperatorCommand   = "operator_command"
	// ActorConsize is Consize acting on its own, such as expiring a session.
	ActorConsize = "service"
)

// Spec fixes the shape of one identity, access or approval event. Producers
// choose a Spec and supply facts; they do not choose the family, kind, result,
// severity or visibility, so every producer records the same event the same way.
type Spec struct {
	Type       string
	Family     Family
	Kind       Kind
	Result     Result
	Severity   Severity
	Visibility Visibility
	// Reason is the default stable reason code.
	Reason  string
	Summary string
	// Restricted events describe failed attempts by people who may not be
	// signed in. Only Instance administrators see them.
	Restricted bool
}

// Identity, access and approval event types.
const (
	// Setup.
	EventSetupCodeIssued       = "setup.token_issued"
	EventSetupCodeRejected     = "setup.token_rejected"
	EventSetupCodeConsumed     = "setup.token_consumed"
	EventFirstAdminCreated     = "setup.first_administrator_created"
	EventSignInSucceeded       = "sign_in.succeeded"
	EventSignInFailed          = "sign_in.failed"
	EventSignInMFAFailed       = "sign_in.mfa_failed"
	EventSignInRateLimited     = "sign_in.rate_limited"
	EventSignInLimitCleared    = "sign_in.limit_cleared"
	EventSignedOut             = "session.signed_out"
	EventSessionRevoked        = "session.revoked"
	EventMFAFactorAdded        = "mfa.factor_added"
	EventMFARecoveryUsed       = "mfa.recovery_code_used"
	EventMFAFactorRemoved      = "mfa.factor_removed"
	EventMFACodesGenerated     = "mfa.recovery_codes_generated"
	EventMFACodesReplaced      = "mfa.recovery_codes_replaced"
	EventMFAReset              = "mfa.reset"
	EventPassChanged           = "password.changed"
	EventPassResetAsked        = "password.reset_requested"
	EventPassResetDone         = "password.reset_completed"
	EventPassResetCancelled    = "password.reset_cancelled"
	EventEmailVerified         = "email.verified"
	EventEmailSettingsChanged  = "email.settings_changed"
	EventEmailDeliveryFailed   = "email.delivery_failed"
	EventUserRoleChanged       = "user.role_changed"
	EventUserApprovalChanged   = "user.approval_permission_changed"
	EventUserDisabled          = "user.disabled"
	EventUserEnabled           = "user.enabled"
	EventInvitationCreated     = "invitation.created"
	EventInvitationResent      = "invitation.resent"
	EventInvitationCancelled   = "invitation.cancelled"
	EventInvitationAccepted    = "invitation.accepted"
	EventInvitationExpired     = "invitation.expired"
	EventSSOSettingsChanged    = "sso.settings_changed"
	EventSSOTested             = "sso.tested"
	EventSSOTestFailed         = "sso.test_failed"
	EventSSOIdentityLinked     = "sso.identity_linked"
	EventSSOIdentityUnlinked   = "sso.identity_unlinked"
	EventSSOAdminKept          = "sso.administrator_kept"
	EventSSOSignInDenied       = "sso.sign_in_denied"
	EventSSOAccessMapChanged   = "sso.access_mapping_changed"
	EventServiceCredCreated    = "service_credential.created"
	EventServiceCredRotated    = "service_credential.rotated"
	EventServiceCredRevoked    = "service_credential.revoked"
	EventServiceCredExpired    = "service_credential.expired"
	EventServiceCredFirstUsed  = "service_credential.first_used"
	EventAccessDenied          = "access.denied"
	EventApprovalRequested     = "approval.requested"
	EventApprovalApproved      = "approval.approved"
	EventApprovalRejected      = "approval.rejected"
	EventApprovalExpired       = "approval.expired"
	EventApprovalInvalidated   = "approval.invalidated"
	EventRecoveryStarted       = "recovery.started"
	EventRecoveryCompleted     = "recovery.completed"
	EventRecoveryFailed        = "recovery.failed"
	identityEventSourceDefault = "identity-store"
)

func spec(eventType string, family Family, kind Kind, result Result, severity Severity, visibility Visibility, reason, summary string) Spec {
	return Spec{Type: eventType, Family: family, Kind: kind, Result: result, Severity: severity, Visibility: visibility, Reason: reason, Summary: summary}
}

func restricted(s Spec) Spec { s.Restricted = true; return s }

// Catalogue lists every identity, access and approval event. A test holds the
// event catalogue in docs/engineering/audit-subsystem.md to this list.
var Catalogue = []Spec{
	// Setup.
	spec(EventSetupCodeIssued, FamilySecurity, KindCommand, ResultSucceeded, SeverityInfo, VisibilitySummary, "setup_token_issued", "Setup token issued"),
	restricted(spec(EventSetupCodeRejected, FamilySecurity, KindDecision, ResultDenied, SeverityWarning, VisibilityDetail, "setup_token_rejected", "Setup token rejected")),
	spec(EventSetupCodeConsumed, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "setup_token_consumed", "Setup token used"),
	spec(EventFirstAdminCreated, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "first_administrator_created", "First administrator created"),

	// Sign-in.
	spec(EventSignInSucceeded, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "sign_in_succeeded", "Signed in"),
	restricted(spec(EventSignInFailed, FamilySecurity, KindDecision, ResultFailed, SeverityWarning, VisibilityDetail, "sign_in_failed", "Sign-in failed")),
	restricted(spec(EventSignInMFAFailed, FamilySecurity, KindDecision, ResultFailed, SeverityWarning, VisibilityDetail, "mfa_failed", "Second factor failed")),
	restricted(spec(EventSignInRateLimited, FamilySecurity, KindDecision, ResultDenied, SeverityWarning, VisibilitySummary, "rate_limited", "Sign-in attempts limited")),
	spec(EventSignInLimitCleared, FamilySecurity, KindCommand, ResultSucceeded, SeverityInfo, VisibilitySummary, "limit_cleared", "Attempt limits cleared"),
	spec(EventSignedOut, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "signed_out", "Signed out"),

	// Sessions.
	spec(EventSessionRevoked, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "session_revoked", "Session ended"),

	// MFA.
	spec(EventMFAFactorAdded, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "factor_added", "Second factor added"),
	spec(EventMFARecoveryUsed, FamilySecurity, KindOutcome, ResultSucceeded, SeverityWarning, VisibilitySummary, "recovery_code_used", "Recovery code used"),
	spec(EventMFAFactorRemoved, FamilySecurity, KindOutcome, ResultSucceeded, SeverityWarning, VisibilitySummary, "factor_removed", "Second factor removed"),
	spec(EventMFACodesGenerated, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "recovery_codes_generated", "Recovery codes generated"),
	spec(EventMFACodesReplaced, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "recovery_codes_replaced", "Recovery codes replaced"),
	spec(EventMFAReset, FamilySecurity, KindOutcome, ResultSucceeded, SeverityWarning, VisibilitySummary, "mfa_reset", "Second factors reset by an administrator"),

	// Password.
	spec(EventPassChanged, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "password_changed", "Password changed"),
	spec(EventPassResetAsked, FamilySecurity, KindCommand, ResultRequested, SeverityInfo, VisibilityDetail, "password_reset_requested", "Password reset requested"),
	spec(EventPassResetDone, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "password_reset_completed", "Password reset completed"),
	spec(EventPassResetCancelled, FamilySecurity, KindCommand, ResultSucceeded, SeverityInfo, VisibilitySummary, "password_reset_cancelled", "Password reset link cancelled"),

	// Email.
	spec(EventEmailVerified, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "email_verified", "Email address verified"),
	spec(EventEmailSettingsChanged, FamilyConfiguration, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "email_settings_changed", "Email settings changed"),
	spec(EventEmailDeliveryFailed, FamilySecurity, KindObservation, ResultFailed, SeverityWarning, VisibilitySummary, "email_delivery_failed", "Email could not be delivered"),

	// Users.
	spec(EventUserRoleChanged, FamilyAuthorization, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "role_changed", "Role changed"),
	spec(EventUserApprovalChanged, FamilyAuthorization, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "approval_permission_changed", "Approval permission changed"),
	spec(EventUserDisabled, FamilyAuthorization, KindOutcome, ResultSucceeded, SeverityWarning, VisibilitySummary, "user_disabled", "Account disabled"),
	spec(EventUserEnabled, FamilyAuthorization, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "user_enabled", "Account enabled"),

	// Invitations.
	spec(EventInvitationCreated, FamilyAuthorization, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "invitation_created", "Invitation created"),
	spec(EventInvitationResent, FamilyAuthorization, KindOutcome, ResultSucceeded, SeverityInfo, VisibilityDetail, "invitation_resent", "Invitation sent again"),
	spec(EventInvitationCancelled, FamilyAuthorization, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "invitation_cancelled", "Invitation cancelled"),
	spec(EventInvitationAccepted, FamilyAuthorization, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "invitation_accepted", "Invitation accepted"),
	spec(EventInvitationExpired, FamilyAuthorization, KindObservation, ResultSucceeded, SeverityInfo, VisibilityDetail, "invitation_expired", "Invitation expired"),

	// SSO.
	spec(EventSSOSettingsChanged, FamilyConfiguration, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "sso_settings_changed", "Sign-in settings changed"),
	spec(EventSSOTested, FamilyConfiguration, KindObservation, ResultSucceeded, SeverityInfo, VisibilitySummary, "sso_tested", "Single sign-on tested"),
	spec(EventSSOTestFailed, FamilyConfiguration, KindObservation, ResultFailed, SeverityWarning, VisibilitySummary, "sso_test_failed", "Single sign-on test failed"),
	spec(EventSSOIdentityLinked, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "sso_identity_linked", "Single sign-on identity linked"),
	spec(EventSSOIdentityUnlinked, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "sso_identity_unlinked", "Single sign-on identity unlinked"),
	spec(EventSSOAdminKept, FamilyAuthorization, KindDecision, ResultAllowed, SeverityWarning, VisibilitySummary, "last_administrator_kept", "Last administrator kept although no group grants the role"),
	restricted(spec(EventSSOSignInDenied, FamilySecurity, KindDecision, ResultDenied, SeverityWarning, VisibilitySummary, "sso_sign_in_denied", "Single sign-on sign-in denied")),
	spec(EventSSOAccessMapChanged, FamilyAuthorization, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "sso_access_mapping_changed", "Access from single sign-on groups changed"),

	// Service credentials.
	spec(EventServiceCredCreated, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "service_credential_created", "Service credential created"),
	spec(EventServiceCredRotated, FamilySecurity, KindOutcome, ResultSucceeded, SeverityInfo, VisibilitySummary, "service_credential_rotated", "Service credential rotated"),
	spec(EventServiceCredRevoked, FamilySecurity, KindOutcome, ResultSucceeded, SeverityWarning, VisibilitySummary, "service_credential_revoked", "Service credential revoked"),
	spec(EventServiceCredExpired, FamilySecurity, KindObservation, ResultSucceeded, SeverityInfo, VisibilitySummary, "service_credential_expired", "Service credential expired"),
	spec(EventServiceCredFirstUsed, FamilySecurity, KindObservation, ResultSucceeded, SeverityInfo, VisibilitySummary, "service_credential_first_used", "Service credential used for the first time"),

	// Access.
	spec(EventAccessDenied, FamilyAuthorization, KindDecision, ResultDenied, SeverityWarning, VisibilitySummary, "permission_denied", "Request refused: permission required"),

	// Approvals.
	spec(EventApprovalRequested, FamilyAuthorization, KindCommand, ResultRequested, SeverityInfo, VisibilitySummary, "approval_requested", "Approval requested"),
	spec(EventApprovalApproved, FamilyAuthorization, KindDecision, ResultAllowed, SeverityInfo, VisibilitySummary, "approval_approved", "Change approved"),
	spec(EventApprovalRejected, FamilyAuthorization, KindDecision, ResultDenied, SeverityInfo, VisibilitySummary, "approval_rejected", "Change rejected"),
	spec(EventApprovalExpired, FamilyAuthorization, KindObservation, ResultInconclusive, SeverityInfo, VisibilitySummary, "approval_expired", "Approval expired"),
	spec(EventApprovalInvalidated, FamilyAuthorization, KindDecision, ResultDenied, SeverityWarning, VisibilitySummary, "approval_invalidated", "Approval no longer valid"),

	// Recovery by the local operator command.
	spec(EventRecoveryStarted, FamilySecurity, KindCommand, ResultRequested, SeverityWarning, VisibilitySummary, "recovery_started", "Administrator recovery started"),
	spec(EventRecoveryCompleted, FamilySecurity, KindOutcome, ResultSucceeded, SeverityWarning, VisibilitySummary, "recovery_completed", "Administrator recovery completed"),
	spec(EventRecoveryFailed, FamilySecurity, KindOutcome, ResultFailed, SeverityError, VisibilitySummary, "recovery_failed", "Administrator recovery failed"),
}

// Lookup returns the Spec for an event type.
func Lookup(eventType string) (Spec, bool) {
	for _, s := range Catalogue {
		if s.Type == eventType {
			return s, true
		}
	}
	return Spec{}, false
}

// Occurrence is what a producer knows about one event.
type Occurrence struct {
	Actor         Actor
	Source        string
	CorrelationID string
	CausationID   string
	// Reason replaces the Spec's reason code when it is more specific.
	Reason string
	// Details are checked against the allowlist like every other event.
	Details map[string]any
	// Origin adds the source address and browser summary.
	Origin Origin
	// IdempotencyKey is optional. Without one, each occurrence is its own event.
	IdempotencyKey string
}

// Event builds the validated, sanitized event for one occurrence. The store
// that owns the change writes it in the same transaction as the change.
func (s Spec) Event(o Occurrence, now time.Time) (Event, error) {
	if s.Type == "" {
		return Event{}, fmt.Errorf("unknown audit event type")
	}
	id := uuid.NewString()
	key := o.IdempotencyKey
	if key == "" {
		key = id
	}
	source := o.Source
	if source == "" {
		source = identityEventSourceDefault
	}
	reason := o.Reason
	if reason == "" {
		reason = s.Reason
	}
	details := map[string]any{}
	for k, v := range o.Details {
		details[k] = v
	}
	o.Origin.addTo(details)
	sanitized, redaction, err := SanitizeDetails(details, DefaultMaxDetailsBytes)
	if err != nil {
		return Event{}, err
	}
	actor := o.Actor
	if display, changed := sanitizeValue(actor.Display); changed {
		actor.Display = display.(string)
	}
	event := Event{
		ID: id, IdempotencyKey: key, Type: s.Type, Family: s.Family, Kind: s.Kind, SchemaVersion: SchemaVersion,
		Timestamp: now.UTC(), RecordedAt: now.UTC(), Actor: actor, Source: source,
		CorrelationID: o.CorrelationID, CausationID: o.CausationID,
		Result: s.Result, Severity: s.Severity, Visibility: s.Visibility,
		ReasonCode: reason, Summary: s.Summary, Details: sanitized, Redaction: redaction,
	}
	if len(sanitized) == 0 {
		event.Details = nil
	}
	return event, event.Validate()
}

// Input is the same event in the form Writer.Append takes, for producers
// outside a store transaction such as an API handler.
func (s Spec) Input(o Occurrence) Input {
	details := map[string]any{}
	for k, v := range o.Details {
		details[k] = v
	}
	o.Origin.addTo(details)
	reason := o.Reason
	if reason == "" {
		reason = s.Reason
	}
	source := o.Source
	if source == "" {
		source = "api"
	}
	return Input{
		IdempotencyKey: o.IdempotencyKey, Type: s.Type, Family: s.Family, Kind: s.Kind,
		Actor: o.Actor, Source: source, CorrelationID: o.CorrelationID, CausationID: o.CausationID,
		Result: s.Result, Severity: s.Severity, Visibility: s.Visibility,
		ReasonCode: reason, Summary: s.Summary, Details: details,
	}
}

// Origin says where a request came from. It is recorded for investigation and
// is visible only to Instance administrators.
//
// The address is the nearest one that is not a configured proxy, so a forged
// forwarding header does not change it. The browser is a short summary such as
// "Firefox on macOS", never the raw User-Agent header.
type Origin struct {
	SourceAddress string
	Browser       string
}

func (o Origin) addTo(details map[string]any) {
	if o.SourceAddress != "" {
		details["source_address"] = o.SourceAddress
	}
	if o.Browser != "" {
		details["browser"] = o.Browser
	}
}

type originContextKey struct{}

// WithOrigin attaches the request origin for stores that write identity events.
func WithOrigin(ctx context.Context, origin Origin) context.Context {
	if origin == (Origin{}) {
		return ctx
	}
	return context.WithValue(ctx, originContextKey{}, origin)
}

// OriginFromContext returns the origin set by WithOrigin.
func OriginFromContext(ctx context.Context) Origin {
	origin, _ := ctx.Value(originContextKey{}).(Origin)
	return origin
}

// NewOrigin builds an Origin from a client address and a User-Agent header.
func NewOrigin(client netip.Addr, userAgent string) Origin {
	o := Origin{Browser: BrowserSummary(userAgent)}
	if client.IsValid() {
		o.SourceAddress = client.Unmap().String()
	}
	return o
}

// BrowserSummary reduces a User-Agent header to a browser and system name. The
// full header identifies a device far more closely than an audit trail needs.
func BrowserSummary(userAgent string) string {
	ua := strings.ToLower(userAgent)
	if strings.TrimSpace(ua) == "" {
		return ""
	}
	browser := "Other browser"
	for _, candidate := range []struct{ token, name string }{
		{"edg/", "Edge"}, {"opr/", "Opera"}, {"firefox/", "Firefox"}, {"chrome/", "Chrome"},
		{"safari/", "Safari"}, {"curl/", "curl"}, {"go-http-client", "Go client"},
	} {
		if strings.Contains(ua, candidate.token) {
			browser = candidate.name
			break
		}
	}
	system := ""
	for _, candidate := range []struct{ token, name string }{
		{"iphone", "iOS"}, {"ipad", "iPadOS"}, {"android", "Android"}, {"windows", "Windows"},
		{"mac os x", "macOS"}, {"macintosh", "macOS"}, {"cros", "ChromeOS"}, {"linux", "Linux"},
	} {
		if strings.Contains(ua, candidate.token) {
			system = candidate.name
			break
		}
	}
	if system == "" {
		return browser
	}
	return browser + " on " + system
}

// RestrictedTypes lists the event types only an Instance administrator sees.
func RestrictedTypes() []string {
	var out []string
	for _, s := range Catalogue {
		if s.Restricted {
			out = append(out, s.Type)
		}
	}
	return out
}

// Restricted details that only Instance administrators see. The operator and
// the written reason of a recovery can name people and incidents.
var restrictedDetails = []string{"source_address", "browser", "operator", "recovery_reason"}

// Restrict returns the events a reader may see. An Instance administrator sees
// everything. Anyone else loses the source address and browser of every event,
// and does not see failed sign-in attempts at all. The input is not changed.
func Restrict(events []Event, instanceAdministrator bool) []Event {
	if instanceAdministrator {
		return events
	}
	out := make([]Event, 0, len(events))
	for _, event := range events {
		if s, ok := Lookup(event.Type); ok && s.Restricted {
			continue
		}
		if hasRestrictedDetail(event.Details) {
			details := make(map[string]any, len(event.Details))
			for k, v := range event.Details {
				details[k] = v
			}
			for _, k := range restrictedDetails {
				delete(details, k)
			}
			event.Details = details
		}
		out = append(out, event)
	}
	return out
}

func hasRestrictedDetail(details map[string]any) bool {
	for _, k := range restrictedDetails {
		if _, ok := details[k]; ok {
			return true
		}
	}
	return false
}
