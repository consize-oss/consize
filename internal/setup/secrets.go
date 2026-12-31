package setup

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

// sensitiveKeys are configuration keys that must hold a reference, never a value.
// Keys ending in _env or _ref are references and are always allowed.
var sensitiveKeys = map[string]bool{
	"token": true, "password": true, "secret": true, "api_key": true, "apikey": true,
	"authorization": true, "bearer_token": true, "client_secret": true, "private_key": true,
}

// urlKeys may carry credentials embedded in the URL.
var urlKeys = map[string]bool{"database_url": true, "base_url": true, "url": true}

// FindPlaintextSecrets returns JSON paths (never values) of configuration entries
// that look like embedded credentials.
func FindPlaintextSecrets(raw []byte) []string {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	var found []string
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, child := range t {
				key := strings.ToLower(k)
				// Maps ending in _env hold environment-variable names (references), not values.
				if strings.HasSuffix(key, "_env") {
					continue
				}
				childPath := path + "." + k
				if s, ok := child.(string); ok && s != "" {
					if sensitiveKeys[key] {
						found = append(found, childPath)
						continue
					}
					if urlKeys[key] && urlHasPassword(s) {
						found = append(found, childPath)
						continue
					}
				}
				walk(childPath, child)
			}
		case []any:
			for i, child := range t {
				walk(path+"["+itoa(i)+"]", child)
			}
		}
	}
	walk("$", doc)
	sort.Strings(found)
	return found
}

func urlHasPassword(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return false
	}
	_, has := u.User.Password()
	return has
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}
