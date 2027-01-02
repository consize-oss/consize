package passkey

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/consize-oss/consize/internal/passkey/passkeytest"
)

const origin = "https://consize.example.com"

var ada = Person{ID: "6f1c1f0e-1d53-4f0e-9a52-5a0c6a1f7b11", Username: "ada", DisplayName: "Ada"}

func site(t *testing.T) *Site {
	t.Helper()
	s, reason := NewSite(origin)
	if s == nil {
		t.Fatal(reason)
	}
	return s
}

func raw(t *testing.T, options any) json.RawMessage {
	t.Helper()
	out, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func register(t *testing.T, s *Site, d *passkeytest.Device) Credential {
	t.Helper()
	options, challenge, err := s.StartRegistration(ada, nil)
	if err != nil {
		t.Fatal(err)
	}
	made, err := s.FinishRegistration(ada, challenge, d.Create(raw(t, options)))
	if err != nil {
		t.Fatal(err)
	}
	return made
}

func TestWherePasskeysWork(t *testing.T) {
	for address, want := range map[string]string{
		"": ReasonNoAddress, "http://127.0.0.1:8080": ReasonNotHTTPS, "http://localhost:8080": ReasonNotHTTPS,
		"https://10.0.0.4": ReasonIPAddress, "https://[::1]:8443": ReasonIPAddress,
		origin: "", "https://localhost:8443": "", origin + ":8443": "",
	} {
		s, reason := NewSite(address)
		if reason != want || (s != nil) != (want == "") {
			t.Errorf("%q: %v %q", address, s, reason)
		}
	}
	if s, _ := NewSite(origin + ":8443"); s.Host() != "consize.example.com" || s.Origin() != origin+":8443" {
		t.Errorf("%q %q", s.Host(), s.Origin())
	}
	var none *Site
	if none.Host() != "" {
		t.Error("no site has a host")
	}
}

func TestRegistrationOptions(t *testing.T) {
	s := site(t)
	options, challenge, err := s.StartRegistration(ada, []Credential{{ID: []byte("held"), Transports: []string{"usb"}}})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Challenge string `json:"challenge"`
		RP        struct {
			ID string `json:"id"`
		} `json:"rp"`
		User struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"user"`
		Timeout     int    `json:"timeout"`
		Attestation string `json:"attestation"`
		Selection   struct {
			UserVerification string `json:"userVerification"`
			ResidentKey      string `json:"residentKey"`
		} `json:"authenticatorSelection"`
		Exclude []struct {
			ID         string   `json:"id"`
			Transports []string `json:"transports"`
		} `json:"excludeCredentials"`
	}
	if err := json.Unmarshal(raw(t, options), &got); err != nil {
		t.Fatal(err)
	}
	if got.Challenge != challenge || len(challenge) < 22 || got.RP.ID != "consize.example.com" || got.User.Name != "ada" || got.Timeout != 300000 ||
		got.Selection.UserVerification != "required" || got.Selection.ResidentKey != "preferred" || got.Attestation != "none" {
		t.Errorf("options: %+v", got)
	}
	if len(got.Exclude) != 1 || got.Exclude[0].ID != "aGVsZA" || !slices.Equal(got.Exclude[0].Transports, []string{"usb"}) {
		t.Errorf("excluded: %+v", got.Exclude)
	}
	if strings.Contains(got.User.ID, "ada") {
		t.Errorf("the user handle names the person: %q", got.User.ID)
	}
	if _, again, _ := s.StartRegistration(ada, nil); again == challenge {
		t.Error("a challenge was repeated")
	}
	if _, _, err := s.StartRegistration(Person{ID: "ada"}, nil); err == nil {
		t.Error("a person without a user id was accepted")
	}
}

func TestRegistrationChecksEveryPart(t *testing.T) {
	s := site(t)
	d := passkeytest.New(t, origin, "consize.example.com")
	d.Flags |= passkeytest.BackupEligible | passkeytest.BackedUp
	d.Transports = []string{"internal", "carrier-pigeon"}
	made := register(t, s, d)
	if string(made.ID) != string(d.ID) || len(made.PublicKey) == 0 || made.SignCount != 1 || !made.BackupEligible || !made.BackedUp || !slices.Equal(made.Transports, []string{"internal"}) {
		t.Errorf("registered: %+v", made)
	}
	for name, change := range map[string]func(*passkeytest.Device){
		"another origin":    func(d *passkeytest.Device) { d.Origin = "https://consize.example.net" },
		"another port":      func(d *passkeytest.Device) { d.Origin = origin + ":8443" },
		"plain HTTP":        func(d *passkeytest.Device) { d.Origin = "http://consize.example.com" },
		"a subdomain":       func(d *passkeytest.Device) { d.Origin = "https://evil.consize.example.com" },
		"another host":      func(d *passkeytest.Device) { d.RPID = "example.com" },
		"another challenge": func(d *passkeytest.Device) { d.Challenge = strings.Repeat("A", 43) },
		"nobody present":    func(d *passkeytest.Device) { d.Flags = passkeytest.Verified },
		"nobody verified":   func(d *passkeytest.Device) { d.Flags = passkeytest.Present },
	} {
		d := passkeytest.New(t, origin, "consize.example.com")
		change(d)
		options, challenge, _ := s.StartRegistration(ada, nil)
		if _, err := s.FinishRegistration(ada, challenge, d.Create(raw(t, options))); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	options, challenge, _ := s.StartRegistration(ada, nil)
	for name, answer := range map[string]string{"empty": `{}`, "text": `"x"`, "no response": `{"id":"AA","rawId":"AA","type":"public-key"}`} {
		if _, err := s.FinishRegistration(ada, challenge, json.RawMessage(answer)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A signature is not a registration.
	if _, err := s.FinishRegistration(ada, challenge, d.Sign(raw(t, options))); err == nil {
		t.Error("a signature was accepted as a registration")
	}
}

func TestUseChecksEveryPart(t *testing.T) {
	s := site(t)
	d := passkeytest.New(t, origin, "consize.example.com")
	held := register(t, s, d)
	ask := func() (json.RawMessage, string) {
		options, challenge, err := s.StartUse(ada, []Credential{held})
		if err != nil {
			t.Fatal(err)
		}
		return raw(t, options), challenge
	}
	options, challenge := ask()
	var got struct {
		RPID             string           `json:"rpId"`
		UserVerification string           `json:"userVerification"`
		Allow            []map[string]any `json:"allowCredentials"`
	}
	if err := json.Unmarshal(options, &got); err != nil || got.RPID != "consize.example.com" || got.UserVerification != "required" || len(got.Allow) != 1 {
		t.Fatalf("options: %+v %v", got, err)
	}
	d.Count = 2
	used, err := s.FinishUse(ada, []Credential{held}, challenge, d.Sign(options))
	if err != nil || used.SignCount != 2 || string(used.ID) != string(held.ID) {
		t.Fatalf("used: %+v %v", used, err)
	}
	for name, change := range map[string]func(*passkeytest.Device){
		"another origin":     func(d *passkeytest.Device) { d.Origin = "https://consize.example.net" },
		"another host":       func(d *passkeytest.Device) { d.RPID = "example.com" },
		"another challenge":  func(d *passkeytest.Device) { d.Challenge = strings.Repeat("A", 43) },
		"a bad signature":    func(d *passkeytest.Device) { d.BadSignature = true },
		"nobody present":     func(d *passkeytest.Device) { d.Flags = passkeytest.Verified },
		"nobody verified":    func(d *passkeytest.Device) { d.Flags = passkeytest.Present },
		"another credential": func(d *passkeytest.Device) { d.ID = []byte("someone else's") },
		"another person":     func(d *passkeytest.Device) { d.UserHandle = []byte("someone else") },
		"a changed kind":     func(d *passkeytest.Device) { d.Flags |= passkeytest.BackupEligible },
	} {
		options, challenge := ask()
		other := *d
		change(&other)
		if _, err := s.FinishUse(ada, []Credential{held}, challenge, other.Sign(options)); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Only the person's own passkeys count.
	options, challenge = ask()
	if _, err := s.FinishUse(ada, nil, challenge, d.Sign(options)); !errors.Is(err, ErrRefused) {
		t.Errorf("unregistered: %v", err)
	}
}

func TestCounter(t *testing.T) {
	s := site(t)
	d := passkeytest.New(t, origin, "consize.example.com")
	held := register(t, s, d)
	for _, c := range []struct {
		stored, sent uint32
		want         error
	}{{5, 6, nil}, {5, 5, ErrCounter}, {5, 4, ErrCounter}, {5, 0, ErrCounter}, {0, 0, nil}, {0, 3, nil}} {
		held.SignCount, d.Count = c.stored, c.sent
		options, challenge, _ := s.StartUse(ada, []Credential{held})
		if _, err := s.FinishUse(ada, []Credential{held}, challenge, d.Sign(raw(t, options))); !errors.Is(err, c.want) {
			t.Errorf("stored %d, sent %d: %v", c.stored, c.sent, err)
		}
	}
}
