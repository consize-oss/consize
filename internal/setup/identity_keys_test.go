package setup

import (
	"encoding/base64"
	"strings"
	"testing"
)

func keyText(fill byte, size int) string {
	raw := make([]byte, size)
	for i := range raw {
		raw[i] = fill
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestIdentityKeyringFromTheEnvironment(t *testing.T) {
	if ring, err := IdentityKeyring(env(nil)); ring != nil || err != nil {
		t.Fatalf("no key set: %v %v", ring, err)
	}
	ring, err := IdentityKeyring(env(map[string]string{IdentityKeyEnv: keyText(1, 32)}))
	if err != nil || ring == nil || ring.PrimaryID() != DefaultIdentityKeyID {
		t.Fatalf("a key: %v %v", ring, err)
	}
	ring, err = IdentityKeyring(env(map[string]string{
		IdentityKeyEnv: keyText(2, 32), IdentityKeyIDEnv: "k2", IdentityPreviousKeyEnv: "k1=" + keyText(1, 32) + ", old=" + keyText(3, 32),
	}))
	if err != nil || ring.PrimaryID() != "k2" {
		t.Fatalf("rotation: %v %v", ring, err)
	}
}

func TestIdentityKeyringRefusesBadInputWithoutEchoingTheKey(t *testing.T) {
	secret := keyText(7, 16)
	for name, values := range map[string]map[string]string{
		"too short":             {IdentityKeyEnv: secret},
		"not base64":            {IdentityKeyEnv: "not base64 !!"},
		"bad id":                {IdentityKeyEnv: keyText(1, 32), IdentityKeyIDEnv: "Bad ID"},
		"previous without main": {IdentityPreviousKeyEnv: "k1=" + keyText(1, 32)},
		"malformed previous":    {IdentityKeyEnv: keyText(1, 32), IdentityPreviousKeyEnv: "nonsense"},
		"duplicate id":          {IdentityKeyEnv: keyText(1, 32), IdentityPreviousKeyEnv: DefaultIdentityKeyID + "=" + keyText(2, 32)},
	} {
		ring, err := IdentityKeyring(env(values))
		if err == nil || ring != nil {
			t.Errorf("%s was accepted", name)
			continue
		}
		for _, v := range values {
			if len(v) > 12 && strings.Contains(err.Error(), v) {
				t.Errorf("%s: the error repeats a key", name)
			}
		}
	}
}
