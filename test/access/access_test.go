package access

import (
	"context"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// operation is one served operation of the API contract.
type operation struct{ method, path, access string }

func (o operation) String() string { return o.method + " " + o.path }
func (o operation) write() bool    { return o.method != http.MethodGet }

var parameter = regexp.MustCompile(`\{[^}]+\}`)

// served reads every operation that is not marked planned. Another test holds
// the contract and the server's routes to each other.
func served(t *testing.T) (operations []operation, methods map[string][]string) {
	t.Helper()
	raw, err := os.ReadFile("../../openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &contract); err != nil {
		t.Fatal(err)
	}
	methods = map[string][]string{}
	for path, verbs := range contract.Paths {
		for verb, node := range verbs {
			method := strings.ToUpper(verb)
			if !slices.Contains([]string{"GET", "POST", "PUT", "PATCH", "DELETE"}, method) {
				continue
			}
			var spec struct {
				Access string `yaml:"x-consize-access"`
				Status string `yaml:"x-consize-status"`
			}
			if err := node.Decode(&spec); err != nil {
				t.Fatal(err)
			}
			if spec.Status == "planned" {
				continue
			}
			if spec.Access == "" {
				t.Errorf("%s %s does not say who may use it", method, path)
			}
			filled := parameter.ReplaceAllString(path, "00000000-0000-4000-8000-000000000001")
			operations = append(operations, operation{method, filled, spec.Access})
			methods[filled] = append(methods[filled], method)
		}
	}
	if len(operations) < 60 {
		t.Fatalf("only %d operations found", len(operations))
	}
	// Signing out ends the session the other requests need.
	slices.SortFunc(operations, func(a, b operation) int {
		if last := strings.Compare(signOutLast(a), signOutLast(b)); last != 0 {
			return last
		}
		return strings.Compare(a.String(), b.String())
	})
	return operations, methods
}

func signOutLast(o operation) string {
	if strings.HasSuffix(o.path, "/sign-out") {
		return "1"
	}
	return "0"
}

// refusals are the codes that mean "not you". Any other answer means that the
// caller reached the operation, which then judged the empty request.
var refusals = []string{"not_signed_in", "session_expired", "permission_denied", "mfa_required", "mfa_enrolment_required", "recent_authentication_required", "csrf_failed", "insecure_transport"}

// Kinds of caller.
const (
	nobody     = "nobody"
	waiting    = "waiting for the second factor"
	unenrolled = "without the second factor they need"
	active     = "signed in"
	program    = "program"
	ended      = "ended"
)

// This says who may do what, separately from the code that decides it.
var allowed = map[string][]string{
	"viewer":   {"read"},
	"operator": {"read", "discovery.run", "recommendations.review", "changes.request", "changes.recover"},
	"approver": {"read", "discovery.run", "recommendations.review", "changes.request", "changes.recover", "changes.approve"},
	"admin":    {"read", "discovery.run", "recommendations.review", "changes.approve", "changes.recover", "policies.manage", "integrations.manage", "access.manage"},
	"reader":   {"read"},
}

// expected returns the refusal a caller should get, or nothing.
func expected(access, kind, role string) string {
	switch {
	case access == "public", access == "public-or-session":
		return ""
	case kind == nobody:
		return "not_signed_in"
	case kind == ended:
		return "session_expired"
	case access == "session-or-bearer":
		return ""
	case access == "any-session", access == "signed-in", access == "mfa-enrolment", access == "mfa-challenge":
		if kind == program {
			return "not_signed_in"
		}
	}
	switch kind {
	case waiting:
		if access == "any-session" || access == "mfa-challenge" {
			return ""
		}
		return "mfa_required"
	case unenrolled:
		if access == "any-session" || access == "mfa-enrolment" {
			return ""
		}
		return "mfa_enrolment_required"
	}
	switch access {
	case "any-session", "signed-in", "mfa-enrolment":
		return ""
	case "mfa-challenge":
		return "permission_denied"
	}
	if slices.Contains(allowed[role], access) {
		return ""
	}
	return "permission_denied"
}

// Every served operation, for every kind of caller, over HTTP.
func TestEveryOperationForEveryCaller(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	_, admin := i.firstAdministrator()
	operations, methods := served(t)

	type caller struct {
		name, kind, role string
		b                *browser
		bearer           string
	}
	callers := []caller{{name: "signed out", kind: nobody, b: i.browser()}, {name: "administrator", kind: active, role: "admin", b: admin},
		{name: "API token", kind: program, role: "operator", b: i.browser(), bearer: i.bearer}}

	created := admin.want(201, "POST", "/api/service-credentials", map[string]any{"name": "reader", "permissions": []string{"read"}, "expires_at": time.Now().Add(time.Hour)})
	value := created.body["value"].(string)
	i.private["service credential"] = value
	callers = append(callers, caller{name: "service credential", kind: program, role: "reader", b: i.browser(), bearer: value})

	for _, p := range []struct {
		name, role string
		approve    bool
	}{{"viewer", "viewer", false}, {"operator", "operator", false}, {"approver", "operator", true}} {
		someone := i.person(p.name, p.role, p.approve)
		b := i.join(someone)
		if someone.seed == nil {
			b.enrol(someone) // replacing recovery codes needs a factor
		}
		callers = append(callers, caller{name: p.name, kind: active, role: p.name, b: b})
	}
	half := i.person("halfway", "admin", false)
	i.join(half)
	pending := i.browser()
	pending.want(200, "POST", "/api/auth/sign-in", fields("identifier", half.name, "password", half.phrase))
	callers = append(callers, caller{name: "pending MFA", kind: waiting, b: pending})
	fresh := i.person("newcomer", "operator", true)
	bare := i.browser()
	bare.want(200, "POST", "/api/auth/sign-in", fields("identifier", fresh.name, "password", fresh.phrase))
	callers = append(callers, caller{name: "MFA not set up", kind: unenrolled, b: bare})
	gone := i.person("leaver", "operator", false)
	left := i.join(gone)
	if _, err := i.identities().DisableUser(context.Background(), gone.id); err != nil {
		t.Fatal(err)
	}
	callers = append(callers, caller{name: "disabled user", kind: ended, b: left})

	for _, c := range callers {
		as := func(r *http.Request) {
			if c.bearer != "" {
				r.Header.Set("Authorization", "Bearer "+c.bearer)
			}
		}
		for _, o := range operations {
			b := c.b.copy() // so that one answer cannot change the next caller
			var body any
			if o.write() {
				body = map[string]any{}
			}
			a := b.send(o.method, o.path, body, as)
			c.b.cookies = b.cookies
			want := expected(o.access, c.kind, c.role)
			got := ""
			if slices.Contains(refusals, a.code()) {
				got = a.code()
			}
			if got != want || want != "" && a.status != 401 && a.status != 403 || a.status == 500 {
				t.Errorf("%s, %s (%s): %d %q, want %q", c.name, o, o.access, a.status, a.code(), want)
			}
		}
		// Methods the contract does not serve do nothing for anyone.
		for path, known := range methods {
			for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
				if slices.Contains(known, method) {
					continue
				}
				if a := c.b.copy().send(method, path, map[string]any{}, as); a.status < 400 {
					t.Errorf("%s, %s %s: %d", c.name, method, path, a.status)
				}
			}
		}
	}
}

// Another site cannot make a signed-in browser change anything.
func TestCrossSiteRequestsAreRefused(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	ada, admin := i.firstAdministrator()
	second := i.browser()
	second.signIn(ada)
	header := func(name, value string) func(*http.Request) {
		return func(r *http.Request) {
			if r.Header.Del(name); value != "" {
				r.Header.Set(name, value)
			}
		}
	}
	tries := map[string]func(*http.Request){
		"no CSRF value":                header("X-Consize-CSRF", ""),
		"a wrong CSRF value":           header("X-Consize-CSRF", strings.Repeat("A", 43)),
		"another session's CSRF value": header("X-Consize-CSRF", second.cookies["consize_csrf"]),
		"another origin":               header("Origin", "https://evil.example"),
		"another port":                 header("Origin", "http://127.0.0.1:1"),
		"a null origin":                header("Origin", "null"),
		"no origin":                    header("Origin", ""),
	}
	operations, _ := served(t)
	writes := 0
	for _, o := range operations {
		if !o.write() {
			continue
		}
		for what, change := range tries {
			if o.access == "public" {
				// Nobody is signed in yet, so only the origin can be checked.
				if strings.Contains(what, "CSRF") {
					continue
				}
				i.browser().refused(what, 403, "csrf_failed", o.method, o.path, map[string]any{}, change)
				continue
			}
			writes++
			body := map[string]any{}
			if o.access == "public-or-session" {
				body["purpose"] = "link" // the part that uses the session
			}
			admin.copy().refused(what, 403, "csrf_failed", o.method, o.path, body, change)
		}
	}
	if writes < 100 {
		t.Errorf("only %d attempts were made", writes)
	}
	admin.want(200, "GET", "/api/resources", nil)
	// Another site cannot read an answer either.
	a := admin.send("GET", "/api/auth/session", nil, header("Origin", "https://evil.example"))
	if a.header.Get("Access-Control-Allow-Origin") != "" || a.header.Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("another origin may read answers: %v", a.header)
	}
}

// A session value that someone planted, or saw earlier, is never the one in
// use after a step up.
func TestSessionFixation(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	ada, _ := i.firstAdministrator()
	b := i.browser()
	planted := strings.Repeat("A", 43)
	b.cookies["consize_session"] = planted
	seen := []string{planted}
	step := func(what string) {
		t.Helper()
		if slices.Contains(seen, b.session()) || b.session() == "" {
			t.Errorf("%s kept an earlier session value", what)
		}
		seen = append(seen, b.session())
	}
	// The browser signs in as if nothing were planted.
	if a := b.send("POST", "/api/auth/sign-in", fields("identifier", ada.name, "password", ada.phrase)); a.status != 200 {
		t.Fatalf("sign in with a planted cookie: %d %s", a.status, a.text)
	}
	step("the password")
	i.pass(5 * time.Minute)
	b.want(200, "POST", "/api/auth/mfa/challenge", map[string]string{"method": "totp", "code": ada.code()})
	step("the second factor")
	i.pass(5 * time.Minute)
	b.want(200, "POST", "/api/auth/reauthenticate", fields("method", "totp", "password", ada.phrase, "code", ada.code()))
	step("confirming identity")
	for n, value := range seen[:len(seen)-1] {
		old := i.browser()
		old.cookies["consize_session"] = value
		if a := old.send("GET", "/api/auth/session", nil); a.status != 401 {
			t.Errorf("earlier value %d still works: %d", n, a.status)
		}
	}
	b.want(200, "GET", "/api/resources", nil)
}
