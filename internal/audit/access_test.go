package audit

import (
	"context"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// What the authentication and access tickets promise to record.
var promisedEvents = map[string][]string{
	"Setup":         {"setup.token_issued", "setup.token_rejected", "setup.token_consumed", "setup.first_administrator_created"},
	"Sign-in":       {"sign_in.succeeded", "sign_in.failed", "sign_in.mfa_failed", "sign_in.rate_limited", "sign_in.limit_cleared", "session.signed_out"},
	"Sessions":      {"session.revoked"},
	"MFA":           {"mfa.factor_added", "mfa.recovery_code_used", "mfa.factor_removed", "mfa.recovery_codes_generated", "mfa.recovery_codes_replaced", "mfa.reset"},
	"Password":      {"password.changed", "password.reset_requested", "password.reset_completed", "password.reset_cancelled"},
	"Email":         {"email.verified", "email.settings_changed", "email.delivery_failed"},
	"Users":         {"user.role_changed", "user.approval_permission_changed", "user.disabled", "user.enabled"},
	"Invitations":   {"invitation.created", "invitation.resent", "invitation.cancelled", "invitation.accepted", "invitation.expired"},
	"SSO":           {"sso.settings_changed", "sso.tested", "sso.test_failed", "sso.identity_linked", "sso.identity_unlinked", "sso.administrator_kept", "sso.sign_in_denied", "sso.access_mapping_changed"},
	"Service creds": {"service_credential.created", "service_credential.rotated", "service_credential.revoked", "service_credential.expired", "service_credential.first_used"},
	"Access":        {"access.denied"},
	"Approvals":     {"approval.requested", "approval.approved", "approval.rejected", "approval.expired", "approval.invalidated"},
	"Recovery":      {"recovery.started", "recovery.completed", "recovery.failed"},
}

func TestCatalogueCoversEveryPromisedEventOnce(t *testing.T) {
	seen := map[string]int{}
	for _, spec := range Catalogue {
		seen[spec.Type]++
	}
	want := 0
	for area, types := range promisedEvents {
		for _, eventType := range types {
			want++
			if seen[eventType] != 1 {
				t.Errorf("%s event %s is in the catalogue %d times", area, eventType, seen[eventType])
			}
		}
	}
	if len(Catalogue) != want {
		t.Errorf("catalogue has %d events, the tickets promise %d", len(Catalogue), want)
	}
}

func TestEveryCatalogueEventBuildsAValidEvent(t *testing.T) {
	now := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	for _, spec := range Catalogue {
		event, err := spec.Event(Occurrence{
			Actor: Actor{Type: ActorPerson, ID: "user-1"}, CorrelationID: "request-1",
			Details: map[string]any{"target_user_id": "user-2"}, Origin: Origin{SourceAddress: "203.0.113.5", Browser: "Firefox on macOS"},
		}, now)
		if err != nil {
			t.Errorf("%s: %v", spec.Type, err)
			continue
		}
		if event.Type != spec.Type || event.Family != spec.Family || event.ReasonCode == "" || event.Summary == "" || event.Details["source_address"] != "203.0.113.5" {
			t.Errorf("%s built %+v", spec.Type, event)
		}
		if event.ID == event.IdempotencyKey && strings.TrimSpace(event.ID) == "" {
			t.Errorf("%s has no identity", spec.Type)
		}
		// The writer accepts the same occurrence, so an API handler and a store agree.
		input := spec.Input(Occurrence{Actor: Actor{Type: ActorPerson, ID: "user-1"}, CorrelationID: "request-1"})
		if input.Type != spec.Type || input.Result != spec.Result || input.Visibility != spec.Visibility {
			t.Errorf("%s input %+v", spec.Type, input)
		}
	}
}

func TestIdentityEventsRefuseSecretsAndTypedNames(t *testing.T) {
	spec, _ := Lookup(EventSignInFailed)
	for _, key := range []string{"username", "email", "name", "password", "code", "recovery_code", "totp_seed", "session_token", "callback_url", "user_agent"} {
		_, err := spec.Event(Occurrence{Actor: Actor{Type: ActorConsize, ID: "consize"}, CorrelationID: "c", Details: map[string]any{key: "value-typed-by-a-person"}}, time.Now())
		if err == nil {
			t.Errorf("a %q detail was accepted", key)
		}
	}
	// A secret-looking value under an allowed field is still redacted.
	event, err := spec.Event(Occurrence{Actor: Actor{Type: ActorConsize, ID: "consize"}, CorrelationID: "c", Details: map[string]any{"reason": "Bearer abcdef0123456789abcdef"}}, time.Now())
	if err != nil || event.Details["reason"] != "[REDACTED]" || !event.Redaction.Applied {
		t.Fatalf("bearer value: %+v %v", event, err)
	}
	if _, err := (Spec{}).Event(Occurrence{}, time.Now()); err == nil {
		t.Fatal("an unknown event type was built")
	}
}

func TestFailedAttemptsAreRestrictedAndNothingElseIs(t *testing.T) {
	want := map[string]bool{EventSetupCodeRejected: true, EventSignInFailed: true, EventSignInMFAFailed: true, EventSignInRateLimited: true, EventSSOSignInDenied: true}
	for _, spec := range Catalogue {
		if spec.Restricted != want[spec.Type] {
			t.Errorf("%s restricted = %v", spec.Type, spec.Restricted)
		}
	}
}

func TestRestrictHidesOriginAndFailedSignInsWithoutChangingTheInput(t *testing.T) {
	build := func(eventType string) Event {
		spec, _ := Lookup(eventType)
		event, err := spec.Event(Occurrence{Actor: Actor{Type: ActorPerson, ID: "u"}, CorrelationID: "c", Origin: Origin{SourceAddress: "203.0.113.5", Browser: "Firefox on macOS"}, Details: map[string]any{"method": "local"}}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	events := []Event{build(EventSignInFailed), build(EventSignInSucceeded), build(EventUserRoleChanged)}
	if got := Restrict(events, true); len(got) != 3 || got[0].Details["source_address"] == nil {
		t.Fatalf("administrator: %+v", got)
	}
	got := Restrict(events, false)
	if len(got) != 2 || got[0].Type != EventSignInSucceeded || got[1].Type != EventUserRoleChanged {
		t.Fatalf("reader: %+v", got)
	}
	for _, event := range got {
		if event.Details["source_address"] != nil || event.Details["browser"] != nil || event.Details["method"] != "local" {
			t.Errorf("%s details: %+v", event.Type, event.Details)
		}
	}
	for _, event := range events {
		if event.Details["source_address"] == nil {
			t.Fatalf("the input was changed: %+v", event)
		}
	}
}

func TestBrowserSummaryNamesNoDevice(t *testing.T) {
	cases := map[string]string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Gecko/20100101 Firefox/125.0":                                              "Firefox on macOS",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36 Edg/124":   "Edge on Windows",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.4 Safari/604.1": "Safari on iOS",
		"curl/8.4.0":              "curl",
		"":                        "",
		"something else entirely": "Other browser",
	}
	for agent, want := range cases {
		if got := BrowserSummary(agent); got != want {
			t.Errorf("%q: %q, want %q", agent, got, want)
		}
	}
	origin := NewOrigin(netip.MustParseAddr("::ffff:192.0.2.1"), "curl/8.4.0")
	if origin.SourceAddress != "192.0.2.1" || origin.Browser != "curl" {
		t.Fatalf("origin %+v", origin)
	}
	if NewOrigin(netip.Addr{}, "").SourceAddress != "" {
		t.Fatal("an invalid address was recorded")
	}
	if ctx := WithOrigin(context.Background(), Origin{}); OriginFromContext(ctx) != (Origin{}) {
		t.Fatal("an empty origin was stored")
	}
}

func TestActorKindsAreDistinct(t *testing.T) {
	kinds := map[string]bool{}
	for _, kind := range []string{ActorPerson, ActorServiceCredential, ActorOperatorCommand, ActorConsize} {
		if kind == "" || kinds[kind] {
			t.Fatalf("actor kind %q", kind)
		}
		kinds[kind] = true
	}
}

// The catalogue in the audit guide is the catalogue in the code.
func TestAuditGuideListsTheCatalogue(t *testing.T) {
	page, err := os.ReadFile("../../docs/engineering/audit-subsystem.md")
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile("(?m)^\\| `([a-z_.]+)` \\| ([a-z]+) \\| ([^|]+) \\|$")
	_, table, found := strings.Cut(string(page), "### Catalogue")
	if !found {
		t.Fatal("the audit guide has no catalogue")
	}
	documented := map[string]string{}
	for _, m := range row.FindAllStringSubmatch(table, -1) {
		documented[m[1]] = m[2]
	}
	for _, spec := range Catalogue {
		family, ok := documented[spec.Type]
		if !ok {
			t.Errorf("the audit guide does not list %s", spec.Type)
		} else if family != string(spec.Family) {
			t.Errorf("%s is %s in the guide and %s in the code", spec.Type, family, spec.Family)
		}
	}
	if len(documented) != len(Catalogue) {
		t.Errorf("the guide lists %d events, the code has %d", len(documented), len(Catalogue))
	}
}

func TestTheOperatorAndWrittenReasonOfARecoveryAreForAdministratorsOnly(t *testing.T) {
	event := Event{Type: EventRecoveryCompleted, Details: map[string]any{"operator": "ops@host", "recovery_reason": "ticket 12", "actions": []string{"clear_mfa"}, "target_user_id": "u1"}}
	got := Restrict([]Event{event}, false)
	if len(got) != 1 {
		t.Fatalf("%d events", len(got))
	}
	for _, key := range []string{"operator", "recovery_reason"} {
		if _, ok := got[0].Details[key]; ok {
			t.Errorf("%s is shown to someone who is not an administrator", key)
		}
	}
	if got[0].Details["target_user_id"] != "u1" || got[0].Details["actions"] == nil {
		t.Errorf("the rest was removed too: %v", got[0].Details)
	}
	if full := Restrict([]Event{event}, true); full[0].Details["operator"] != "ops@host" {
		t.Error("an administrator does not see the operator")
	}
}
