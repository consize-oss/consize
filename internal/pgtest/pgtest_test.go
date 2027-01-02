package pgtest

import "testing"

func TestAMissingDatabaseIsAFailureOnlyInCI(t *testing.T) {
	for _, c := range []struct {
		address, ci string
		required    bool
	}{{"", "", false}, {"", "true", true}, {"postgres://x", "true", false}, {"postgres://x", "", false}} {
		address, required := decide(func(name string) string { return map[string]string{Variable: c.address, "CI": c.ci}[name] })
		if address != c.address || required != c.required {
			t.Errorf("%+v: %q %v", c, address, required)
		}
	}
}
