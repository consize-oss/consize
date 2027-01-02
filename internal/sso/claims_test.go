package sso

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestGroupClaimIsReadExactlyOrRefused(t *testing.T) {
	for name, c := range map[string]struct {
		claim, token string
		groups       []string
		problem      string
	}{
		"list":                       {"groups", `{"groups":["a","b b"]}`, []string{"a", "b b"}, ""},
		"one name":                   {"groups", `{"groups":"a"}`, []string{"a"}, ""},
		"empty list":                 {"groups", `{"groups":[]}`, nil, ""},
		"missing":                    {"groups", `{}`, nil, ""},
		"not configured":             {"", `{"groups":["a"],"":["b"]}`, nil, ""},
		"another claim":              {"roles", `{"groups":["a"],"roles":["r"]}`, []string{"r"}, ""},
		"other case":                 {"groups", `{"Groups":["a"]}`, nil, ""},
		"null":                       {"groups", `{"groups":null}`, nil, GroupsInvalid},
		"a null in the list":         {"groups", `{"groups":["a",null]}`, nil, GroupsInvalid},
		"an empty name":              {"groups", `{"groups":["a",""]}`, nil, GroupsInvalid},
		"an empty string":            {"groups", `{"groups":""}`, nil, GroupsInvalid},
		"a number in the list":       {"groups", `{"groups":["a",1]}`, nil, GroupsInvalid},
		"an object":                  {"groups", `{"groups":{"a":true}}`, nil, GroupsInvalid},
		"objects in the list":        {"groups", `{"groups":[{"name":"a"}]}`, nil, GroupsInvalid},
		"too many, listed elsewhere": {"groups", `{"_claim_names":{"groups":"src1"},"_claim_sources":{"src1":{"endpoint":"https://x"}}}`, nil, GroupsIncomplete},
		"elsewhere and here":         {"groups", `{"groups":["a"],"_claim_names":{"groups":"src1"}}`, nil, GroupsIncomplete},
		"another claim elsewhere":    {"groups", `{"groups":["a"],"_claim_names":{"address":"src1"}}`, []string{"a"}, ""},
		"malformed elsewhere":        {"groups", `{"groups":["a"],"_claim_names":["groups"]}`, nil, GroupsInvalid},
		"too many, short form":       {"groups", `{"hasgroups":true}`, nil, GroupsIncomplete},
		"short form as a word":       {"groups", `{"hasgroups":"true"}`, nil, GroupsIncomplete},
		"short form says no":         {"groups", `{"hasgroups":false}`, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var claims map[string]json.RawMessage
			if err := json.Unmarshal([]byte(c.token), &claims); err != nil {
				t.Fatal(err)
			}
			got := readIdentity("i", "s", c.claim, claims)
			if !slices.Equal(got.Groups, c.groups) || got.GroupsProblem != c.problem {
				t.Fatalf("%q %q", got.Groups, got.GroupsProblem)
			}
		})
	}
}

func TestOnlyAClearYesVerifiesAnAddress(t *testing.T) {
	for raw, want := range map[string]bool{`true`: true, `"true"`: true, `false`: false, `"false"`: false, `"True"`: false, `1`: false, `null`: false, `["true"]`: false} {
		got := readIdentity("i", "s", "", map[string]json.RawMessage{"email": json.RawMessage(`"a@example.com"`), "email_verified": json.RawMessage(raw)})
		if got.EmailVerified != want || got.Email != "a@example.com" {
			t.Errorf("%s: %+v", raw, got)
		}
	}
	got := readIdentity("i", "s", "", map[string]json.RawMessage{"email": json.RawMessage(`["a@example.com"]`), "name": json.RawMessage(`7`), "auth_time": json.RawMessage(`1700000000`)})
	if got.EmailVerified || got.Email != "" || got.Name != "" || got.AuthenticatedAt.Unix() != 1700000000 {
		t.Errorf("%+v", got)
	}
}
