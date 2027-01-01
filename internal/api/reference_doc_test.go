package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/auth"
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/policy"
	"github.com/consize-oss/consize/internal/store"
	"github.com/consize-oss/consize/pkg/plugin"
)

// referenceRow matches a route row such as "| GET | `/api/jobs` | `read` |".
var referenceRow = regexp.MustCompile("(?m)^\\| (GET|POST|PUT|PATCH|DELETE) \\| `(/api/[^`]*)` \\| (public|any caller|any session|signed in|`[a-z.]+`) \\|")

// docs/reference/api.md states who may call each route. Hold it to the running
// server and the OpenAPI contract so it cannot drift back into fiction.
func TestAPIReferenceMatchesServerAuthorization(t *testing.T) {
	page, err := os.ReadFile("../../docs/reference/api.md")
	if err != nil {
		t.Fatal(err)
	}
	// A planned operation is not served, so the page must not offer it.
	operations := map[string]bool{}
	_, contract := loadContract(t)
	for _, o := range contract {
		if !o.planned() {
			operations[o.String()] = true
		}
	}

	// Planned operations are contract only. The server has no route to check.
	_, declared := loadContract(t)
	for _, operation := range declared {
		if operation.planned() {
			delete(operations, operation.String())
		}
	}

	roles := []string{auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin}
	var callers []auth.TokenConfig
	for _, role := range roles {
		name := "REFERENCE_DOC_" + strings.ToUpper(role)
		t.Setenv(name, role+strings.Repeat("-", 32))
		callers = append(callers, auth.TokenConfig{Subject: role, Role: role, TokenEnv: name})
	}
	cfg := bootstrap.Config{Auth: auth.Config{Enabled: true, Tokens: callers}}
	server, err := NewServer(store.NewMemory(), plugin.NewManager(), policy.NewEngine(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// status returns the code and the body of one request.
	status := func(method, route, role string) (int, string) {
		r := httptest.NewRequest(method, route, strings.NewReader("{}"))
		if role != "" {
			r.Header.Set("Authorization", "Bearer "+role+strings.Repeat("-", 32))
		}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}

	// Accounts are managed only by a signed-in person, so a token that holds
	// the permission is still asked to sign in.
	person := map[string]bool{}
	parameter := regexp.MustCompile(`\{[^}]+\}`)
	for _, rt := range server.routes() {
		if rt.person != nil {
			person[parameter.ReplaceAllString(rt.pattern, "{}")] = true
		}
	}

	// Every operation has a row and every route line parses, so a new or
	// mistyped route cannot slip past the checks below.
	rows := referenceRow.FindAllStringSubmatch(string(page), -1)
	listed := map[string]bool{}
	for _, row := range rows {
		listed[row[1]+" "+row[2]] = true
	}
	for operation := range operations {
		if !listed[operation] {
			t.Errorf("docs/reference/api.md does not list %s", operation)
		}
	}
	for _, line := range strings.Split(string(page), "\n") {
		if strings.HasPrefix(line, "|") && strings.Contains(line, "`/api/") && !referenceRow.MatchString(line) {
			t.Errorf("unreadable route row: %s", line)
		}
	}
	for _, row := range rows {
		method, documented, required := row[1], row[2], strings.Trim(row[3], "`")
		t.Run(method+" "+documented, func(t *testing.T) {
			if !operations[method+" "+documented] {
				t.Fatal("not in openapi/openapi.yaml")
			}
			route := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(documented, "1")
			anonymous, _ := status(method, route, "")
			if required == "public" {
				if anonymous == http.StatusUnauthorized || method == http.MethodGet && anonymous != http.StatusOK {
					t.Fatalf("anonymous request: %d", anonymous)
				}
				return
			}
			if anonymous != http.StatusUnauthorized {
				t.Fatalf("anonymous request: %d", anonymous)
			}
			// These depend on who is signed in; sessions_test.go covers them.
			if strings.HasPrefix(required, "any ") || required == "signed in" {
				return
			}
			if !auth.Permission(required).Valid() {
				t.Fatalf("unknown permission %s", required)
			}
			for _, role := range roles {
				allowed := auth.Identity{Role: role, Kind: auth.KindToken}.Can(auth.Permission(required))
				got, _ := status(method, route, role)
				refused := got == http.StatusUnauthorized || got == http.StatusForbidden
				if person[parameter.ReplaceAllString(documented, "{}")] {
					if want := map[bool]int{true: http.StatusUnauthorized, false: http.StatusForbidden}[allowed]; got != want {
						t.Fatalf("%s requesting a signed-in route: %d, want %d", role, got, want)
					}
				} else if allowed == refused {
					t.Fatalf("%s requesting a %s route: %d", role, required, got)
				}
				// A trailing slash must not reach the operation with less.
				// A 404 counts only when no operation ran.
				slashed, body := status(method, route+"/", role)
				unrouted := slashed == http.StatusMethodNotAllowed || slashed == http.StatusNotFound &&
					(strings.Contains(body, "unknown recommendation") || strings.Contains(body, "page not found"))
				if !allowed && !person[parameter.ReplaceAllString(documented, "{}")] && slashed != http.StatusForbidden && !unrouted {
					t.Fatalf("%s requesting %s/: %d", role, route, slashed)
				}
			}
		})
	}
}
