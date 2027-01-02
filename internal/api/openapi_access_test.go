package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
	"gopkg.in/yaml.v3"
)

type contractOp struct {
	method, path string
	spec         map[string]any
}

func (o contractOp) planned() bool { return o.spec["x-consize-status"] == "planned" }

// access reports whether the operation belongs to the authentication and access
// contract, whose rules keep applying once it is served.
func (o contractOp) access() bool {
	tags, _ := o.spec["tags"].([]any)
	return slices.Contains(tags, any("Access"))
}

func (o contractOp) String() string { return o.method + " " + o.path }

func loadContract(t *testing.T) (map[string]any, []contractOp) {
	t.Helper()
	raw, err := os.ReadFile("../../openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	var operations []contractOp
	for path, item := range document["paths"].(map[string]any) {
		for method, value := range item.(map[string]any) {
			if method == "parameters" {
				continue
			}
			operations = append(operations, contractOp{strings.ToUpper(method), path, value.(map[string]any)})
		}
	}
	return document, operations
}

// resolve follows a local $ref and returns its target and name.
func resolve(t *testing.T, document map[string]any, node map[string]any) (map[string]any, string) {
	t.Helper()
	ref, ok := node["$ref"].(string)
	if !ok {
		return node, ""
	}
	target := document
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	for _, part := range parts {
		next, ok := target[part].(map[string]any)
		if !ok {
			t.Fatalf("unresolved reference %s", ref)
		}
		target = next
	}
	return target, parts[len(parts)-1]
}

// properties calls visit for every property reachable from a schema.
func properties(t *testing.T, document, schema map[string]any, seen map[string]bool, visit func(name string, property map[string]any)) {
	t.Helper()
	schema, name := resolve(t, document, schema)
	if name != "" {
		if seen[name] {
			return
		}
		seen[name] = true
	}
	for _, key := range []string{"items", "additionalProperties"} {
		if child, ok := schema[key].(map[string]any); ok {
			properties(t, document, child, seen, visit)
		}
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		children, _ := schema[key].([]any)
		for _, child := range children {
			properties(t, document, child.(map[string]any), seen, visit)
		}
	}
	children, _ := schema["properties"].(map[string]any)
	for name, value := range children {
		property := value.(map[string]any)
		resolved, _ := resolve(t, document, property)
		visit(name, resolved)
		properties(t, document, property, seen, visit)
	}
}

func contentSchemas(t *testing.T, document, node map[string]any) []map[string]any {
	t.Helper()
	node, _ = resolve(t, document, node)
	var schemas []map[string]any
	content, _ := node["content"].(map[string]any)
	for _, media := range content {
		if schema, ok := media.(map[string]any)["schema"].(map[string]any); ok {
			schemas = append(schemas, schema)
		}
	}
	return schemas
}

var sensitiveName = regexp.MustCompile(`(?i)password|token|secret|hash|salt|private_key|api_?key|^key$|^code$|credential|recovery_codes?|otpauth|invitation_link|^value$`)

// URLs are logged, so this covers names that would put a secret in one. An ID
// of a credential and the OIDC authorization code belong there.
var sensitiveParameter = regexp.MustCompile(`(?i)password|token|secret|private_key|recovery|api_?key`)

// A planned operation describes no running behavior, so the server must not
// serve it. Implementing one fails this test until its marker is removed.
func TestOpenAPIPlannedOperationsAreNotServed(t *testing.T) {
	_, operations := loadContract(t)
	server, err := NewServer(store.NewMemory(), plugin.NewManager(), policy.NewEngine(), bootstrap.Config{})
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()
	parameter := regexp.MustCompile(`\{[^}]+\}`)
	for _, o := range operations {
		if !o.planned() {
			if o.spec["x-stability-level"] != nil {
				t.Errorf("%s: a served operation must not keep the planned stability level", o)
			}
			continue
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(o.method, parameter.ReplaceAllString(o.path, "1"), nil))
		// A handler can answer 404 for an unknown ID, so require the router's own.
		if recorder.Code != http.StatusNotFound || strings.TrimSpace(recorder.Body.String()) != "404 page not found" {
			t.Errorf("%s is marked planned but the server answered %d %s", o, recorder.Code, recorder.Body)
		}
	}
}

func TestOpenAPIAccessOperationsDeclareAccess(t *testing.T) {
	document, operations := loadContract(t)
	permissionSchema := document["components"].(map[string]any)["schemas"].(map[string]any)["Permission"].(map[string]any)
	levels := []any{"public", "public-or-session", "mfa-challenge", "mfa-enrolment", "any-session", "session-or-bearer", "signed-in"}
	levels = append(levels, permissionSchema["enum"].([]any)...)
	for _, o := range operations {
		if !o.access() {
			continue
		}
		access, _ := o.spec["x-consize-access"].(string)
		if !slices.Contains(levels, any(access)) {
			t.Errorf("%s: unknown or missing x-consize-access %q", o, access)
		}
		if o.planned() && (o.spec["x-stability-level"] != "alpha" || o.spec["x-consize-ticket"] == nil) {
			t.Errorf("%s: planned operations need x-stability-level alpha and an owning ticket", o)
		}
		requirements, declared := o.spec["security"].([]any)
		if !declared {
			t.Errorf("%s: security must be declared, not inherited", o)
			continue
		}
		var schemes []string
		for _, requirement := range requirements {
			for scheme := range requirement.(map[string]any) {
				schemes = append(schemes, scheme)
			}
		}
		slices.Sort(schemes)
		want := map[string]string{"public": "", "session-or-bearer": "bearerAuth,cookieAuth"}
		expected, special := want[access]
		if !special {
			expected = "cookieAuth"
		}
		// Service credentials may work with approval requests, never decide them.
		if slices.Contains(bearerOperations, o.spec["operationId"].(string)) {
			expected = "bearerAuth,cookieAuth"
		}
		if got := strings.Join(schemes, ","); got != expected {
			t.Errorf("%s: access %q requires security %q, got %q", o, access, expected, got)
		}
		if o.method == http.MethodGet || access == "public" {
			continue
		}
		// Required, unless the operation also works without a cookie.
		optional := access == "public-or-session" || strings.Contains(expected, "bearerAuth")
		csrf := false
		parameters, _ := o.spec["parameters"].([]any)
		for _, parameter := range parameters {
			resolved, _ := resolve(t, document, parameter.(map[string]any))
			csrf = csrf || resolved["name"] == "X-Consize-CSRF" && (optional || resolved["required"] == true)
		}
		if !csrf {
			t.Errorf("%s changes state with a session cookie and must declare X-Consize-CSRF", o)
		}
	}
}

func TestOpenAPIAccessErrorsHaveStableCodesAndExamples(t *testing.T) {
	document, operations := loadContract(t)
	components := document["components"].(map[string]any)
	codeSchema := components["schemas"].(map[string]any)["AccessError"].(map[string]any)["properties"].(map[string]any)["code"].(map[string]any)
	declared := map[string]bool{}
	for _, code := range codeSchema["enum"].([]any) {
		declared[code.(string)] = false
	}
	for _, o := range operations {
		if !o.access() {
			continue
		}
		for status, value := range o.spec["responses"].(map[string]any) {
			if status < "400" {
				continue
			}
			response := value.(map[string]any)
			media, _ := response["content"].(map[string]any)["application/json"].(map[string]any)
			if media["schema"].(map[string]any)["$ref"] != "#/components/schemas/AccessError" {
				t.Errorf("%s %s: errors must use AccessError", o, status)
			}
			examples, _ := media["examples"].(map[string]any)
			if len(examples) == 0 {
				t.Errorf("%s %s: no example", o, status)
			}
			for name, example := range examples {
				resolved, _ := resolve(t, document, example.(map[string]any))
				if code := resolved["value"].(map[string]any)["code"]; code != name {
					t.Errorf("%s %s: example %s carries code %v", o, status, name, code)
				}
				if _, known := declared[name]; !known {
					t.Errorf("%s %s: undeclared code %s", o, status, name)
				}
				declared[name] = true
			}
		}
	}
	for code, used := range declared {
		if !used {
			t.Errorf("code %s is declared but no operation returns it", code)
		}
	}
}

// Secrets go in as write-only request fields and never come back, except for
// the values shown once, which are marked.
func TestOpenAPIAccessSchemasDoNotReturnSecrets(t *testing.T) {
	document, operations := loadContract(t)
	var oneTime []string
	// Objects with no fixed shape cannot be inspected, so each is listed.
	openObjects := []string{"current", "proposed", "public_key"}
	for _, o := range operations {
		parameters, _ := o.spec["parameters"].([]any)
		for _, value := range parameters {
			parameter, _ := resolve(t, document, value.(map[string]any))
			name := parameter["name"].(string)
			if (parameter["in"] == "path" || parameter["in"] == "query") && sensitiveParameter.MatchString(name) {
				t.Errorf("%s: %s must not travel in the %s", o, name, parameter["in"])
			}
		}
		if !o.access() {
			continue
		}
		if body, ok := o.spec["requestBody"].(map[string]any); ok {
			writesSensitive := false
			for _, schema := range contentSchemas(t, document, body) {
				properties(t, document, schema, map[string]bool{}, func(name string, property map[string]any) {
					if sensitiveName.MatchString(name) && property["writeOnly"] != true {
						t.Errorf("%s: request field %s must be writeOnly", o, name)
					}
					if property["x-consize-one-time"] == true {
						t.Errorf("%s: request field %s cannot be a one-time display", o, name)
					}
					writesSensitive = writesSensitive || property["writeOnly"] == true
				})
			}
			refusals, _ := o.spec["responses"].(map[string]any)["403"].(map[string]any)
			if writesSensitive && !strings.Contains(fmt.Sprint(refusals["description"]), "insecure_transport") {
				t.Errorf("%s takes a secret and must refuse plain public HTTP with insecure_transport", o)
			}
		}
		for status, value := range o.spec["responses"].(map[string]any) {
			headers, _ := value.(map[string]any)["headers"].(map[string]any)
			for header := range headers {
				if !slices.Contains([]string{"X-Request-ID", "Retry-After", "Location"}, header) {
					t.Errorf("%s %s: unreviewed response header %s", o, status, header)
				}
			}
			// AccessError.code is a fixed list, checked in the errors test.
			if status >= "400" {
				continue
			}
			for _, schema := range contentSchemas(t, document, value.(map[string]any)) {
				properties(t, document, schema, map[string]bool{}, func(name string, property map[string]any) {
					if property["writeOnly"] == true {
						t.Errorf("%s %s: response carries write-only field %s", o, status, name)
					}
					if property["additionalProperties"] == true && !slices.Contains(openObjects, name) {
						t.Errorf("%s %s: unreviewed open object %s", o, status, name)
					}
					switch {
					case property["x-consize-one-time"] == true:
						if o.method == http.MethodGet {
							t.Errorf("%s: a value shown once cannot come from a GET", o)
						}
						oneTime = append(oneTime, o.spec["operationId"].(string)+" "+name)
					// Flags, counts and objects, whose own fields are walked.
					case sensitiveName.MatchString(name) && !inspectable(property):
						t.Errorf("%s %s: response field %s could return a secret", o, status, name)
					}
				})
			}
		}
	}
	slices.Sort(oneTime)
	// Adding a value to this list is a security decision.
	want := []string{
		"confirmTotpEnrolment recovery_codes", "createInvitation invitation_link", "createPasswordResetLink url",
		"createServiceCredential value", "regenerateRecoveryCodes recovery_codes",
		"registerPasskey recovery_codes", "resendInvitation invitation_link",
		"rotateServiceCredential value", "startTotpEnrolment otpauth_uri", "startTotpEnrolment secret",
	}
	if got := slices.Compact(oneTime); !slices.Equal(got, want) {
		t.Errorf("one-time displays changed: got %v, want %v", got, want)
	}
}

var bearerOperations = []string{"listApprovals", "getApproval", "requestApproval", "cancelApprovalRequest"}

// accessTable pins who may call each Access operation, and which need recent
// authentication (marked "!"). Changing it is a security decision.
var accessTable = []string{
	"getSignInStatus public",
	"verifySetupToken public",
	"createFirstAdministrator public",
	"signIn public",
	"signOut any-session",
	"getCurrentSession session-or-bearer",
	"reauthenticate mfa-enrolment",
	"getReauthenticationPasskeyOptions signed-in",
	"listMfaFactors mfa-enrolment",
	"startTotpEnrolment mfa-enrolment!",
	"confirmTotpEnrolment mfa-enrolment!",
	"startPasskeyEnrolment mfa-enrolment!",
	"registerPasskey mfa-enrolment!",
	"renameMfaFactor signed-in",
	"removeMfaFactor signed-in!",
	"regenerateRecoveryCodes signed-in!",
	"getPasskeyChallenge mfa-challenge",
	"completeMfaChallenge mfa-challenge",
	"useRecoveryCode mfa-challenge",
	"verifyEmail public",
	"resendEmailVerification signed-in",
	"requestPasswordReset public",
	"completePasswordReset public",
	"changePassword signed-in!",
	"updateOwnProfile signed-in",
	"dismissNotice signed-in",
	"listOwnSessions signed-in",
	"revokeOwnSession signed-in",
	"revokeOtherSessions signed-in",
	"unlinkSso signed-in!",
	"listUsers access.manage",
	"getUser access.manage",
	"updateUser access.manage!",
	"disableUser access.manage!",
	"enableUser access.manage!",
	"revokeUserSessions access.manage!",
	"resetUserMfa access.manage!",
	"listUserSessions access.manage",
	"revokeUserSession access.manage!",
	"createPasswordResetLink access.manage!",
	"cancelPasswordResetLinks access.manage!",
	"listInvitations access.manage",
	"createInvitation access.manage!",
	"resendInvitation access.manage!",
	"cancelInvitation access.manage!",
	"inspectInvitation public",
	"acceptInvitation public",
	"startSso public-or-session",
	"completeSso public",
	"getSsoSettings access.manage",
	"updateSsoSettings access.manage!",
	"testSsoConnection access.manage!",
	"testSsoSignIn access.manage!",
	"listGroupMappings access.manage",
	"createGroupMapping access.manage!",
	"updateGroupMapping access.manage!",
	"deleteGroupMapping access.manage!",
	"getSignInSettings access.manage",
	"updateSignInSettings access.manage!",
	"getEmailSettings access.manage",
	"updateEmailSettings access.manage!",
	"sendTestEmail access.manage!",
	"listServiceCredentials access.manage",
	"createServiceCredential access.manage!",
	"rotateServiceCredential access.manage!",
	"revokeServiceCredential access.manage!",
	"listApprovals read",
	"requestApproval changes.request",
	"getApproval read",
	"approveRequest changes.approve!",
	"rejectRequest changes.approve",
	"cancelApprovalRequest changes.request",
}

func TestOpenAPIAccessLevelsAndImpliedErrors(t *testing.T) {
	document, operations := loadContract(t)
	permissions := document["components"].(map[string]any)["schemas"].(map[string]any)["Permission"].(map[string]any)["enum"].([]any)
	table := map[string]string{}
	for _, entry := range accessTable {
		id, access, _ := strings.Cut(entry, " ")
		table[id] = access
	}
	seen := 0
	for _, o := range operations {
		if !o.access() {
			continue
		}
		seen++
		id := o.spec["operationId"].(string)
		access, _ := o.spec["x-consize-access"].(string)
		recent := o.spec["x-consize-recent-authentication"] == true
		got := access
		if recent {
			got += "!"
		}
		if table[id] != got {
			t.Errorf("%s: access %q, table says %q", id, got, table[id])
		}
		codes := map[string]bool{}
		for _, response := range o.spec["responses"].(map[string]any) {
			content, _ := response.(map[string]any)["content"].(map[string]any)
			media, _ := content["application/json"].(map[string]any)
			examples, _ := media["examples"].(map[string]any)
			for code := range examples {
				codes[code] = true
			}
		}
		var required []string
		mutating := o.method != http.MethodGet
		if access != "public" && access != "public-or-session" {
			required = append(required, "not_signed_in", "session_expired")
		}
		if access == "signed-in" || slices.Contains(permissions, any(access)) {
			required = append(required, "mfa_required", "mfa_enrolment_required")
		}
		if slices.Contains(permissions, any(access)) {
			required = append(required, "permission_denied")
		}
		if recent {
			required = append(required, "recent_authentication_required")
		}
		if mutating {
			required = append(required, "rate_limited")
			if access != "public-or-session" {
				required = append(required, "csrf_failed")
			}
		}
		for _, code := range required {
			if !codes[code] {
				t.Errorf("%s: its access implies error %s", id, code)
			}
		}
	}
	if seen != len(accessTable) {
		t.Errorf("table lists %d operations, contract has %d", len(accessTable), seen)
	}
}

func TestOpenAPIReturnPathStaysLocal(t *testing.T) {
	document, _ := loadContract(t)
	start := document["components"].(map[string]any)["schemas"].(map[string]any)["SsoStart"].(map[string]any)
	pattern := regexp.MustCompile(start["properties"].(map[string]any)["return_to"].(map[string]any)["pattern"].(string))
	for _, value := range []string{"/", "/approvals", "/a?b=1#c"} {
		if !pattern.MatchString(value) {
			t.Errorf("%q should be allowed", value)
		}
	}
	// Browsers strip tabs and newlines and treat a backslash as a slash.
	for _, value := range []string{"//evil.example", "/\\evil.example", "/\t/evil.example", "/\n/evil.example", "https://evil.example", "evil"} {
		if pattern.MatchString(value) {
			t.Errorf("%q must be refused", value)
		}
	}
}

// inspectable values cannot themselves be a secret: flags, counts, and objects
// or lists of objects, whose own fields are walked.
func inspectable(property map[string]any) bool {
	items, _ := property["items"].(map[string]any)
	return property["type"] == "boolean" || property["type"] == "integer" || property["type"] == "object" || items["$ref"] != nil
}
