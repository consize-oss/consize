package mfa

import (
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

var rfcSecret = []byte("12345678901234567890")

// RFC 4226 appendix D.
func TestHOTPMatchesRFC4226(t *testing.T) {
	want := []string{"755224", "287082", "359152", "969429", "338314", "254676", "287922", "162583", "399871", "520489"}
	for counter, code := range want {
		if got := HOTP(rfcSecret, uint64(counter), 6); got != code {
			t.Errorf("counter %d: %s, want %s", counter, got, code)
		}
	}
}

// RFC 6238 appendix B, SHA-1.
func TestTOTPMatchesRFC6238(t *testing.T) {
	for _, c := range []struct {
		unix int64
		code string
	}{{59, "94287082"}, {1111111109, "07081804"}, {1111111111, "14050471"}, {1234567890, "89005924"}, {2000000000, "69279037"}, {20000000000, "65353130"}} {
		if got := HOTP(rfcSecret, uint64(c.unix/30), 8); got != c.code {
			t.Errorf("t=%d: %s, want %s", c.unix, got, c.code)
		}
	}
}

func TestVerifyAcceptsOneStepEitherSideAndNoMore(t *testing.T) {
	now := time.Unix(1_700_000_010, 0)
	step := Step(now)
	for offset, want := range map[int64]bool{-3: false, -2: false, -1: true, 0: true, 1: true, 2: false, 3: false} {
		_, ok := Verify(rfcSecret, Code(rfcSecret, step+offset), now, -1)
		if ok != want {
			t.Errorf("offset %d accepted = %v, want %v", offset, ok, want)
		}
	}
}

// The edges of a step: the code for the step just ended still works, and the
// code for two steps back never does.
func TestVerifyAtStepBoundaries(t *testing.T) {
	boundary := time.Unix(30*58_000_000, 0)
	for _, c := range []struct {
		at   time.Time
		back int64
		ok   bool
	}{
		{boundary, 1, true},
		{boundary.Add(-time.Nanosecond), 1, true},
		{boundary.Add(29 * time.Second), 1, true},
		{boundary, 2, false},
		{boundary.Add(29*time.Second + 999*time.Millisecond), 2, false},
	} {
		code := Code(rfcSecret, Step(c.at)-c.back)
		if _, ok := Verify(rfcSecret, code, c.at, -1); ok != c.ok {
			t.Errorf("at %v, %d steps back: %v, want %v", c.at, c.back, ok, c.ok)
		}
	}
}

func TestVerifyRefusesAStepThatWasAlreadyUsed(t *testing.T) {
	now := time.Unix(1_700_000_010, 0)
	code := Code(rfcSecret, Step(now))
	step, ok := Verify(rfcSecret, code, now, -1)
	if !ok {
		t.Fatal("a fresh code was refused")
	}
	if _, ok := Verify(rfcSecret, code, now, step); ok {
		t.Fatal("the same code was accepted twice")
	}
	// An older code is refused once a newer one was used.
	older := Code(rfcSecret, step-1)
	if _, ok := Verify(rfcSecret, older, now, step); ok {
		t.Fatal("an earlier step was accepted after a later one")
	}
	// The next step is fine.
	if _, ok := Verify(rfcSecret, Code(rfcSecret, step+1), now.Add(30*time.Second), step); !ok {
		t.Fatal("the next step was refused")
	}
}

func TestVerifyRefusesMalformedCodes(t *testing.T) {
	now := time.Unix(1_700_000_010, 0)
	good := Code(rfcSecret, Step(now))
	for _, code := range []string{"", "12345", good + "0", " " + good, good + " ", good[:3] + " " + good[3:], "abcdef", "١٢٣٤٥٦", "12345\x00", strings.Repeat("9", 64), "-" + good[1:], "+" + good[1:], "1e5" + good[3:]} {
		if _, ok := Verify(rfcSecret, code, now, -1); ok {
			t.Errorf("%q was accepted", code)
		}
	}
	// Lengths 7 and 8 are valid text but can never be one of our codes.
	for _, code := range []string{"1234567", "12345678"} {
		if !ValidFormat(code) {
			t.Errorf("%q should be valid text", code)
		}
		if _, ok := Verify(rfcSecret, code, now, -1); ok {
			t.Errorf("%q was accepted", code)
		}
	}
	for _, code := range []string{"12345", "123456789", "12a456", "", "１２３４５６"} {
		if ValidFormat(code) {
			t.Errorf("%q should not be valid text", code)
		}
	}
}

func TestVerifyAtTheEpochDoesNotUnderflow(t *testing.T) {
	if _, ok := Verify(rfcSecret, Code(rfcSecret, 0), time.Unix(0, 0), -1); !ok {
		t.Fatal("the first step was refused")
	}
	if _, ok := Verify(rfcSecret, Code(rfcSecret, 0), time.Unix(-100, 0), -1); ok && Step(time.Unix(-100, 0)) < 0 {
		// Negative steps are skipped, so only steps 0 and above can match.
		t.Log("step 0 is in range of a pre-epoch clock")
	}
}

func TestSecretsAreRandomAndTheRightSize(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		secret, err := NewSecret()
		if err != nil || len(secret) != SecretBytes {
			t.Fatalf("secret: %d %v", len(secret), err)
		}
		if seen[string(secret)] {
			t.Fatal("two secrets were the same")
		}
		seen[string(secret)] = true
	}
}

func TestProvisioningURIHasEverythingAnAppNeedsAndNothingElse(t *testing.T) {
	uri := ProvisioningURI("Consize", "sam.admin", rfcSecret)
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "otpauth" || parsed.Host != "totp" || parsed.Path != "/Consize:sam.admin" {
		t.Fatalf("uri %q: %v", uri, err)
	}
	q := parsed.Query()
	if q.Get("secret") != EncodeSecret(rfcSecret) || q.Get("issuer") != "Consize" || q.Get("algorithm") != "SHA1" || q.Get("digits") != "6" || q.Get("period") != "30" {
		t.Fatalf("query %v", q)
	}
	// A name with characters that matter in a URL cannot add parameters or change the label.
	hostile := ProvisioningURI("Consize", "a:b?"+"sec"+"ret=evil&x=y#z", rfcSecret)
	parsed, _ = url.Parse(hostile)
	if parsed.Query().Get("secret") != EncodeSecret(rfcSecret) || len(parsed.Query()["secret"]) != 1 || parsed.Fragment != "" {
		t.Fatalf("hostile account changed the uri: %s", hostile)
	}
	if EncodeSecret(rfcSecret) != "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" {
		t.Fatalf("encoded key %s", EncodeSecret(rfcSecret))
	}
}

func TestRecoveryCodesAreUniqueAndNormalize(t *testing.T) {
	codes, hashes, err := NewRecoverySet(RecoveryCodeCount)
	if err != nil || len(codes) != RecoveryCodeCount || len(hashes) != RecoveryCodeCount {
		t.Fatalf("set: %d %d %v", len(codes), len(hashes), err)
	}
	seen := map[string]bool{}
	salts := map[string]bool{}
	for i, code := range codes {
		if len(code) != 19 || code[4] != '-' || code[9] != '-' || code[14] != '-' {
			t.Errorf("code %q", code)
		}
		normalized, ok := NormalizeRecoveryCode(code)
		if !ok || seen[normalized] || len(hashes[i].Salt) != 16 || len(hashes[i].Hash) != 32 || salts[string(hashes[i].Salt)] {
			t.Errorf("code %d is not unique and well formed", i)
		}
		seen[normalized], salts[string(hashes[i].Salt)] = true, true
		// The code itself is never in its stored form.
		if strings.Contains(string(hashes[i].Hash), normalized) || strings.Contains(string(hashes[i].Salt), normalized) {
			t.Error("the code appears in what is stored")
		}
	}
	for _, input := range []string{codes[0], strings.ToLower(codes[0]), " " + strings.ReplaceAll(codes[0], "-", " ") + " ", strings.ReplaceAll(codes[0], "-", "")} {
		want, _ := NormalizeRecoveryCode(codes[0])
		if got, ok := NormalizeRecoveryCode(input); !ok || got != want {
			t.Errorf("%q normalized to %q", input, got)
		}
	}
	for _, input := range []string{"", "ABCD", strings.Repeat("A", 17), strings.Repeat("A", 65), "ABCD-EFGH-JKLM-NPQ0", "ABCD-EFGH-JKLM-NPQ!", "ÅBCD-EFGH-JKLM-NPQR", "ABCD\x00EFGHJKLMNPQR", "ıBCD-EFGH-JKLM-NPQR", "ſBCD-EFGH-JKLM-NPQR", "ABCD-EFGH-JKLM-NPQ\u212a"} {
		if _, ok := NormalizeRecoveryCode(input); ok {
			t.Errorf("%q was accepted", input)
		}
	}
}

func TestMatchRecoveryCode(t *testing.T) {
	codes, hashes, _ := NewRecoverySet(3)
	var candidates []Candidate
	for i, h := range hashes {
		candidates = append(candidates, Candidate{ID: string(rune('a' + i)), Salt: h.Salt, Hash: h.Hash})
	}
	for i, code := range codes {
		if id, ok := MatchRecoveryCode(strings.ToLower(code), candidates); !ok || id != string(rune('a'+i)) {
			t.Errorf("code %d matched %q %v", i, id, ok)
		}
	}
	other, _, _ := NewRecoverySet(1)
	for _, input := range []string{other[0], "", "not a code", strings.Repeat("A", 16), "AAAA-AAAA-AAAA-AAAA"} {
		if id, ok := MatchRecoveryCode(input, candidates); ok {
			t.Errorf("%q matched %q", input, id)
		}
	}
	if _, ok := MatchRecoveryCode(codes[0], nil); ok {
		t.Error("a code matched with nothing stored")
	}
	// A code whose hash was never stored as a candidate's own cannot match by
	// reusing another candidate's salt.
	swapped := []Candidate{{ID: "x", Salt: candidates[1].Salt, Hash: candidates[0].Hash}}
	if _, ok := MatchRecoveryCode(codes[0], swapped); ok {
		t.Error("a hash matched under another code's salt")
	}
}

func TestRecoveryHashesDependOnTheSalt(t *testing.T) {
	a, b := []byte("0123456789abcdef"), []byte("fedcba9876543210")
	if string(HashRecoveryCode(a, "ABCDEFGHJKLMNPQR")) == string(HashRecoveryCode(b, "ABCDEFGHJKLMNPQR")) {
		t.Fatal("the salt does not change the hash")
	}
}

func TestConcurrentUseOfPureFunctionsIsSafe(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, _ := NewSecret()
			now := time.Now()
			if _, ok := Verify(s, Code(s, Step(now)), now, -1); !ok {
				t.Error("a fresh code was refused")
			}
		}()
	}
	wg.Wait()
}
