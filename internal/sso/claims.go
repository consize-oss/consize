package sso

import (
	"encoding/json"
	"time"
)

// Identity is what a verified ID token says. Email is the address the provider
// put in the token, and EmailVerified is true only if the provider said, with a
// true value, that it checked that address. Neither identifies the person:
// only Issuer and Subject do.
type Identity struct {
	Issuer, Subject   string
	Email             string
	EmailVerified     bool
	Name              string
	PreferredUsername string
	// Groups is the configured claim, and GroupsProblem is set instead when the
	// token does not hold the whole list in a form Consize can trust.
	Groups        []string
	GroupsProblem string
	// AuthenticatedAt is when the provider last checked the person, if it said.
	AuthenticatedAt time.Time
}

// Values of GroupsProblem.
const (
	GroupsInvalid    = "groups_invalid"
	GroupsIncomplete = "groups_incomplete"
)

// verifiedClaim reads email_verified. Providers send a boolean; a few send the
// word "true" as a string. Anything else, including a missing claim, is false.
func verifiedClaim(raw json.RawMessage) bool {
	var flag bool
	if json.Unmarshal(raw, &flag) == nil {
		return flag
	}
	var word string
	return json.Unmarshal(raw, &word) == nil && word == "true"
}

// text reads a claim that is only a label. Another type counts as missing.
func text(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

// readGroups reads the claim with exactly the configured name. It holds a list
// of names, or one name. A provider that omits the claim reports no groups. One
// that had too many to send says so elsewhere in the token, and that must not
// be mistaken for a short list.
func readGroups(claims map[string]json.RawMessage, name string) (groups []string, problem string) {
	if name == "" {
		return nil, ""
	}
	// OpenID Connect distributed claims, which Entra ID uses above its limit.
	if raw, ok := claims["_claim_names"]; ok {
		var elsewhere map[string]json.RawMessage
		if json.Unmarshal(raw, &elsewhere) != nil {
			return nil, GroupsInvalid
		}
		if _, ok := elsewhere[name]; ok {
			return nil, GroupsIncomplete
		}
	}
	// Entra ID's shorter form of the same, for the implicit flow.
	if raw, ok := claims["hasgroups"]; ok && name == "groups" && string(raw) != "false" {
		return nil, GroupsIncomplete
	}
	raw, ok := claims[name]
	if !ok {
		return nil, ""
	}
	// Pointers, because a null would otherwise read as an empty name.
	var list []*string
	if string(raw) != "null" && json.Unmarshal(raw, &list) == nil {
		for _, group := range list {
			if group == nil || *group == "" {
				return nil, GroupsInvalid
			}
			groups = append(groups, *group)
		}
		return groups, ""
	}
	if one := text(raw); one != "" {
		return []string{one}, ""
	}
	return nil, GroupsInvalid
}

func readIdentity(issuer, subject, groupClaim string, claims map[string]json.RawMessage) Identity {
	out := Identity{Issuer: issuer, Subject: subject, Email: text(claims["email"]), EmailVerified: verifiedClaim(claims["email_verified"]),
		Name: text(claims["name"]), PreferredUsername: text(claims["preferred_username"])}
	out.Groups, out.GroupsProblem = readGroups(claims, groupClaim)
	var at float64
	if json.Unmarshal(claims["auth_time"], &at) == nil && at > 0 {
		out.AuthenticatedAt = time.Unix(int64(at), 0)
	}
	return out
}
