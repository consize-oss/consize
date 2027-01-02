package setup

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/email/emailtest"
	"github.com/consize-oss/consize/internal/sso"
	"github.com/consize-oss/consize/internal/sso/ssotest"
	"github.com/consize-oss/consize/internal/store"
)

const apiValue = "fixture-api-value-0123456789"

// accountConfig is a working configuration with accounts turned on.
func accountConfig(change map[string]any) map[string]any {
	settings := map[string]any{
		"enabled":         true,
		"tokens":          []map[string]string{{"subject": "a", "role": "operator", "token_env": "API_ENV"}},
		"encryption_keys": []map[string]string{{"id": "primary", "env": "KEY_VALUE"}},
	}
	maps.Copy(settings, change)
	return map[string]any{"auth": settings}
}

// diagnose runs doctor and fails if any secret it was given is in the report.
func diagnose(t *testing.T, cfg map[string]any, values map[string]string, roots *x509.CertPool) Report {
	t.Helper()
	all := map[string]string{"API_ENV": apiValue, "KEY_VALUE": keyText(1, 32)}
	maps.Copy(all, values)
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), cfg), Getenv: env(all), Timeout: 5 * time.Second, RootCAs: roots})
	text, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range all {
		if len(value) > 5 && strings.Contains(string(text), value) {
			t.Errorf("the report prints the value of %s", name)
		}
	}
	return r
}

func expect(t *testing.T, r Report, id string, status Status, words ...string) {
	t.Helper()
	c, ok := find(r, id)
	if !ok || c.Status != status {
		t.Errorf("%s: want %s, got %+v", id, status, c)
		return
	}
	if (status == Fail || status == Warn) && c.Remedy == "" {
		t.Errorf("%s has no remedy", id)
	}
	for _, word := range words {
		if !strings.Contains(c.Message+" "+c.Remedy, word) {
			t.Errorf("%s does not mention %q: %+v", id, word, c)
		}
	}
}

func TestDoctorDeveloperMode(t *testing.T) {
	path := writeConfig(t, t.TempDir(), map[string]any{})
	r := Doctor(context.Background(), DoctorOptions{ConfigPath: path, Addr: "127.0.0.1:0"})
	expect(t, r, "auth.tokens", Warn, "developer mode")
	if _, ok := find(r, "auth.exposure"); ok || !r.OK {
		t.Errorf("loopback must be fine: %+v", r.Checks)
	}
	for _, addr := range []string{"0.0.0.0:0", ":0"} {
		r = Doctor(context.Background(), DoctorOptions{ConfigPath: path, Addr: addr})
		expect(t, r, "auth.exposure", Fail, addr)
	}
	r = Doctor(context.Background(), DoctorOptions{ConfigPath: writeConfig(t, t.TempDir(), accountConfig(nil)), Addr: "0.0.0.0:0", Getenv: env(map[string]string{"API_ENV": apiValue, "KEY_VALUE": keyText(1, 32)})})
	if _, ok := find(r, "auth.exposure"); ok {
		t.Error("with accounts on, any address may be used")
	}
}

func TestDoctorPublicAddress(t *testing.T) {
	r := diagnose(t, accountConfig(nil), nil, nil)
	expect(t, r, "auth.address", Warn, "auth.public_url is not set")
	expect(t, r, "auth.cookies", Pass, "local mode")
	expect(t, r, "auth.accounts", Warn, "CONSIZE_DATABASE_URL")
	if !r.OK {
		t.Errorf("tokens alone must still work: %v", r.Failed())
	}

	r = diagnose(t, accountConfig(map[string]any{"public_url": "http://127.0.0.1:3000"}), nil, nil)
	expect(t, r, "auth.address", Warn, "only on this machine")
	expect(t, r, "auth.cookies", Pass, "local mode")

	r = diagnose(t, accountConfig(map[string]any{"public_url": "http://consize.example.com"}), nil, nil)
	expect(t, r, "auth.address", Fail, "must use https")
	if r.OK {
		t.Error("a public address without HTTPS must fail")
	}
}

func TestDoctorHTTPS(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	trusted := x509.NewCertPool()
	trusted.AddCert(server.Certificate())
	port := server.Listener.Addr().(*net.TCPAddr).Port
	closed, err := FreePort()
	if err != nil {
		t.Fatal(err)
	}

	address := func(url string) map[string]any {
		return accountConfig(map[string]any{"public_url": url, "trusted_proxies": []string{"10.0.0.0/8"}})
	}
	r := diagnose(t, address(server.URL), nil, trusted)
	expect(t, r, "auth.address", Pass)
	expect(t, r, "auth.cookies", Pass, "Secure")
	expect(t, r, "auth.https", Pass)
	expect(t, diagnose(t, address(server.URL), nil, x509.NewCertPool()), "auth.https", Warn, "does not trust")
	expect(t, diagnose(t, address(fmt.Sprintf("https://localhost:%d", port)), nil, trusted), "auth.https", Warn, "another name")
	expect(t, diagnose(t, address(strings.Replace(plain.URL, "http:", "https:", 1)), nil, trusted), "auth.https", Warn, "without HTTPS")
	expect(t, diagnose(t, address("https://"+closed), nil, trusted), "auth.https", Warn, "does not answer")

	r = diagnose(t, accountConfig(map[string]any{"public_url": server.URL}), nil, trusted)
	expect(t, r, "auth.cookies", Warn, "auth.trusted_proxies")
	r = diagnose(t, accountConfig(map[string]any{"public_url": server.URL, "trusted_proxies": []string{"0.0.0.0/0"}}), nil, trusted)
	expect(t, r, "auth.address", Fail, "trusts every address")
}

func TestDoctorEncryptionKeySettings(t *testing.T) {
	expect(t, diagnose(t, accountConfig(nil), nil, nil), "auth.encryption_key", Pass, "primary")
	expect(t, diagnose(t, accountConfig(nil), map[string]string{"KEY_VALUE": ""}, nil), "auth.encryption_key", Fail, "KEY_VALUE is not set")
	expect(t, diagnose(t, accountConfig(nil), map[string]string{"KEY_VALUE": "not base64 !!"}, nil), "auth.encryption_key", Fail, "KEY_VALUE", "base64")
	expect(t, diagnose(t, accountConfig(nil), map[string]string{"KEY_VALUE": keyText(1, 16)}, nil), "auth.encryption_key", Fail, "32 bytes")
	expect(t, diagnose(t, accountConfig(nil), map[string]string{IdentityPreviousKeyEnv: "old=" + keyText(2, 32)}, nil), "auth.encryption_key", Warn, "ignored")
}

func TestDoctorDeploymentEmailAndClientCredentials(t *testing.T) {
	t.Setenv("MAIL_PW", "")
	section := map[string]any{"host": "smtp.example.com", "port": 587, "username": "consize", "password_env": "MAIL_PW", "sender_address": "consize@example.com"}
	cfg := accountConfig(nil)
	cfg["email"] = section
	expect(t, diagnose(t, cfg, nil, nil), "email.settings", Fail, "MAIL_PW")
	t.Setenv("MAIL_PW", "fixture-mail-value")
	expect(t, diagnose(t, cfg, nil, nil), "email.settings", Fail, "PostgreSQL")
	expect(t, diagnose(t, map[string]any{"email": section}, nil, nil), "email.settings", Fail, "authentication")

	for name, entries := range map[string][]map[string]string{
		"reused":    {{"env": "API_ENV", "issuer": "https://id.example.com"}},
		"the key":   {{"env": "KEY_VALUE", "issuer": "https://id.example.com"}},
		"twice":     {{"env": "ONE", "issuer": "https://id.example.com"}, {"env": "ONE", "issuer": "https://b.example.com"}},
		"no issuer": {{"env": "ONE", "issuer": "id.example.com"}},
	} {
		r := diagnose(t, accountConfig(map[string]any{"client_credentials": entries}), nil, nil)
		if c, _ := find(r, "sso.credentials"); c.Status != Fail {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

// accountDatabase returns an empty database address.
func accountDatabase(t *testing.T) (admin *pgx.Conn, schema, address string) {
	t.Helper()
	base := os.Getenv("CONSIZE_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("CONSIZE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema = fmt.Sprintf("consize_setup_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(ctx)
	})
	separator := "?"
	if strings.Contains(base, "?") {
		separator = "&"
	}
	return admin, schema, base + separator + "search_path=" + schema
}

func keyring(t *testing.T, id string, fill byte) *store.Keyring {
	t.Helper()
	key, err := store.SecretKeyFromBase64(id, keyText(fill, 32))
	if err != nil {
		t.Fatal(err)
	}
	ring, err := store.NewKeyring(key)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func TestPostgresDoctorSetupAndEncryptionKey(t *testing.T) {
	ctx := context.Background()
	admin, schema, address := accountDatabase(t)
	values := map[string]string{"CONSIZE_DATABASE_URL": address}

	r := diagnose(t, accountConfig(nil), values, nil)
	expect(t, r, "auth.setup", Skip, "not ready")
	var tables int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = $1`, schema).Scan(&tables); err != nil || tables != 0 || !r.OK {
		t.Fatalf("doctor created %d tables (%v), failures %v", tables, err, r.Failed())
	}

	st, err := store.OpenPostgres(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r = diagnose(t, accountConfig(nil), values, nil)
	expect(t, r, "auth.setup", Warn, "no administrator", "consize setup-token")
	expect(t, r, "email.server", Skip)
	expect(t, r, "sso.provider", Skip)
	if !r.OK {
		t.Errorf("a new installation must be able to start: %v", r.Failed())
	}

	// Without a listed key, sign-in with two factors or single sign-on is limited.
	noKey := accountConfig(map[string]any{"encryption_keys": nil})
	expect(t, diagnose(t, noKey, values, nil), "auth.encryption_key", Warn, "no encryption key")
	fromEnv := maps.Clone(values)
	fromEnv[IdentityKeyEnv] = keyText(1, 32)
	expect(t, diagnose(t, noKey, fromEnv, nil), "auth.encryption_key", Warn, "client secret cannot be saved", "auth.encryption_keys")
	fromEnv[IdentityKeyEnv] = keyText(1, 8)
	expect(t, diagnose(t, accountConfig(nil), fromEnv, nil), "auth.encryption_key", Fail, IdentityKeyEnv)

	_, hash, err := store.NewOneTimeSecret()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateOneTimeToken(ctx, store.NewOneTimeToken{Purpose: store.PurposeSetup, Hash: hash, ExpiresAt: time.Now().Add(store.SetupLifetime)}); err != nil {
		t.Fatal(err)
	}
	const stored = "$argon2id$v=19$example$c29tZXNhbHRzb21l$aGFzaGhhc2hoYXNoaGFzaGhhc2g"
	user, err := st.CreateFirstAdministrator(ctx, store.FirstAdministrator{SetupTokenHash: hash, Username: "root", Email: "root@example.com", PasswordHash: stored})
	if err != nil {
		t.Fatal(err)
	}
	st.SetIdentityKeyring(keyring(t, "primary", 1))
	if _, err := st.AddTOTPFactor(ctx, user.ID, "phone", []byte("fixture-totp-value-01")); err != nil {
		t.Fatal(err)
	}
	r = diagnose(t, accountConfig(nil), values, nil)
	expect(t, r, "auth.setup", Pass)
	if _, found := find(r, "auth.sealed_data"); found || !r.OK {
		t.Errorf("the right key: %+v", r.Checks)
	}

	// A lost or replaced key would lock everyone out, so Consize must not start.
	replaced := maps.Clone(values)
	replaced["KEY_VALUE"] = keyText(9, 32)
	expect(t, diagnose(t, accountConfig(nil), replaced, nil), "auth.sealed_data", Fail, "is not the one", "original key")
	renamed := accountConfig(map[string]any{"encryption_keys": []map[string]string{{"id": "second", "env": "KEY_VALUE"}}})
	expect(t, diagnose(t, renamed, values, nil), "auth.sealed_data", Fail, `"primary"`, "not configured")
	expect(t, diagnose(t, noKey, values, nil), "auth.sealed_data", Fail, "no key is set")

	if err := st.EnqueueEmail(ctx, "security_notice", email.Message{ID: "m1", To: "root@example.com"}, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `DELETE FROM `+schema+`.mfa_factors`); err != nil {
		t.Fatal(err)
	}
	expect(t, diagnose(t, accountConfig(nil), replaced, nil), "auth.sealed_data", Fail)
	if r = diagnose(t, accountConfig(nil), values, nil); !r.OK {
		t.Errorf("a waiting message with the right key: %v", r.Failed())
	}
}

func TestPostgresDoctorMailServer(t *testing.T) {
	ctx := context.Background()
	_, _, address := accountDatabase(t)
	st, err := store.OpenPostgres(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetIdentityKeyring(keyring(t, "primary", 1))
	phrase := "fixture-mail-value"
	server := emailtest.Start(t, emailtest.Options{Username: "consize", Password: phrase})
	values := map[string]string{"CONSIZE_DATABASE_URL": address, "MAIL": phrase}
	save := func(change func(*email.Settings), phrase string) {
		t.Helper()
		s := email.Settings{Host: "127.0.0.1", Port: server.Port, Encryption: email.StartTLS, Username: "consize", SenderAddress: "consize@example.com", CACertificate: server.CA, Timeout: 5 * time.Second}
		if change != nil {
			change(&s)
		}
		if err := st.SaveEmailSettings(ctx, s, &phrase); err != nil {
			t.Fatal(err)
		}
	}
	save(nil, phrase)
	expect(t, diagnose(t, accountConfig(nil), values, nil), "email.server", Pass, "no message was sent")
	if got := server.Received(); len(got) != 0 {
		t.Errorf("doctor sent %d messages", len(got))
	}
	replaced := maps.Clone(values)
	replaced["KEY_VALUE"] = keyText(9, 32)
	expect(t, diagnose(t, accountConfig(nil), replaced, nil), "email.server", Warn, "cannot be read")

	closed, err := FreePort()
	if err != nil {
		t.Fatal(err)
	}
	var port int
	fmt.Sscanf(closed, "127.0.0.1:%d", &port)
	save(func(s *email.Settings) { s.Port = port }, phrase)
	r := diagnose(t, accountConfig(nil), values, nil)
	expect(t, r, "email.server", Warn, "cannot be reached")
	if !r.OK {
		t.Error("a mail server that is down must not stop Consize from starting")
	}
	save(nil, "fixture-wrong-value")
	expect(t, diagnose(t, accountConfig(nil), values, nil), "email.server", Warn, "refused the username or password")
	save(func(s *email.Settings) { s.CACertificate = "" }, phrase)
	expect(t, diagnose(t, accountConfig(nil), values, nil), "email.server", Warn, "not trusted")

	// The configuration file wins over what is saved.
	t.Setenv("MAIL_PW", phrase)
	ca := t.TempDir() + "/ca.pem"
	if err := os.WriteFile(ca, []byte(server.CA), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := accountConfig(nil)
	cfg["email"] = map[string]any{"host": "127.0.0.1", "port": server.Port, "username": "consize", "password_env": "MAIL_PW", "sender_address": "consize@example.com", "ca_file": ca}
	expect(t, diagnose(t, cfg, values, nil), "email.server", Pass)
}

func TestPostgresDoctorSingleSignOn(t *testing.T) {
	ctx := context.Background()
	_, _, address := accountDatabase(t)
	st, err := store.OpenPostgres(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	provider := ssotest.New(t)
	ring := keyring(t, "primary", 1)
	keyID, sealed, err := ring.Seal([]byte(ssotest.ClientPassphrase), sso.CredentialContext(provider.URL))
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(0)
	save := func(change func(*store.SSOProvider)) {
		t.Helper()
		revision++
		if _, err := st.UpdateSSOProvider(ctx, func(*store.SSOProvider) (store.SSOProvider, error) {
			p := store.SSOProvider{DisplayName: "Example", IssuerURL: provider.URL, ClientID: ssotest.ClientID, CredentialKeyID: keyID, SealedCredential: sealed, CACertificate: provider.CA(), UninvitedAccess: "deny", DefaultRole: "viewer", Revision: revision}
			if change != nil {
				change(&p)
			}
			return p, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	values := map[string]string{"CONSIZE_DATABASE_URL": address, "CLIENT": ssotest.ClientPassphrase, IdentityKeyEnv: keyText(1, 32)}
	local := map[string]any{"allow_loopback_issuer": true}
	with := func(change map[string]any) map[string]any {
		merged := maps.Clone(local)
		maps.Copy(merged, change)
		return accountConfig(merged)
	}
	save(nil)
	expect(t, diagnose(t, with(nil), values, nil), "sso.provider", Pass, "test sign-in")
	// The server does not use the environment key for this secret.
	expect(t, diagnose(t, with(map[string]any{"encryption_keys": nil}), values, nil), "sso.provider", Warn, "no key is set")
	expect(t, diagnose(t, accountConfig(nil), values, nil), "sso.provider", Warn, "blocked address")

	provider.Metadata = func(m map[string]any) { m["issuer"] = "https://other.example.com" }
	r := diagnose(t, with(nil), values, nil)
	expect(t, r, "sso.provider", Warn, "issuer failed")
	if !r.OK {
		t.Error("a provider that is down must not stop Consize from starting")
	}
	provider.Metadata = nil

	fromEnv := func(p *store.SSOProvider) { p.CredentialEnv, p.CredentialKeyID, p.SealedCredential = "CLIENT", "", nil }
	save(fromEnv)
	expect(t, diagnose(t, with(nil), values, nil), "sso.provider", Warn, "does not list CLIENT")
	declared := with(map[string]any{"client_credentials": []map[string]string{{"env": "CLIENT", "issuer": provider.URL}}})
	expect(t, diagnose(t, declared, values, nil), "sso.provider", Pass)
	unset := maps.Clone(values)
	unset["CLIENT"] = ""
	expect(t, diagnose(t, declared, unset, nil), "sso.provider", Warn, "CLIENT is not set")
}

func TestPostgresDoctorNoticesAChangedPublicAddress(t *testing.T) {
	ctx := context.Background()
	_, _, address := accountDatabase(t)
	st, err := store.OpenPostgres(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	provider := ssotest.New(t)
	keyID, sealed, err := keyring(t, "primary", 1).Seal([]byte("x"), sso.CredentialContext(provider.URL))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := st.UpdateSSOProvider(ctx, func(*store.SSOProvider) (store.SSOProvider, error) {
		callback := "http://127.0.0.1:3000/api/auth/sso/callback"
		return store.SSOProvider{DisplayName: "Example", IssuerURL: provider.URL, ClientID: "c", CredentialKeyID: keyID, SealedCredential: sealed, CACertificate: provider.CA(), UninvitedAccess: "deny", DefaultRole: "viewer", Revision: 1, TestedRevision: 1, TestedAt: &now, TestedCallback: callback, EnabledCallback: callback, Enabled: true}, nil
	}); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"CONSIZE_DATABASE_URL": address}
	at := func(url string) map[string]any {
		return accountConfig(map[string]any{"allow_loopback_issuer": true, "public_url": url})
	}
	expect(t, diagnose(t, at("http://127.0.0.1:3000"), values, nil), "sso.provider", Pass)
	expect(t, diagnose(t, at("http://127.0.0.1:3001"), values, nil), "sso.provider", Warn, "different public address")
}

func TestPostgresDoctorWarnsBeforeAHostNameChange(t *testing.T) {
	ctx := context.Background()
	_, _, address := accountDatabase(t)
	st, err := store.OpenPostgres(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	user, err := st.CreateUser(ctx, store.NewUser{Username: "ada", Email: "ada@example.com", DisplayName: "Ada", Role: store.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"CONSIZE_DATABASE_URL": address}
	at := func(url string) Report {
		return diagnose(t, accountConfig(map[string]any{"public_url": url}), values, nil)
	}
	absent := func(r Report) {
		t.Helper()
		for _, c := range r.Checks {
			if c.ID == "auth.passkeys" {
				t.Errorf("unexpected: %+v", c)
			}
		}
	}
	absent(at("https://old.example.com"))
	codes := make([]store.RecoveryCodeHash, 10)
	for i := range codes {
		codes[i] = store.RecoveryCodeHash{Salt: bytes.Repeat([]byte{byte(i + 1)}, 16), Hash: bytes.Repeat([]byte{byte(i + 1)}, 32)}
	}
	if _, _, err := st.RegisterPasskey(ctx, store.NewPasskey{UserID: user.ID, Label: "laptop", CredentialID: []byte("id"), PublicKey: []byte("key"), RelyingParty: "old.example.com", RecoveryCodes: codes}); err != nil {
		t.Fatal(err)
	}
	absent(at("https://old.example.com"))
	expect(t, at("https://new.example.com"), "auth.passkeys", Warn, "new.example.com", "old.example.com", "People: 1. People with no other factor: 1", "before changing auth.public_url")
}

func TestFirstRunSaysWhenSetupIsMissing(t *testing.T) {
	for _, required := range []bool{true, false} {
		f := &fakeAPI{}
		mux := http.NewServeMux()
		mux.Handle("/", f.handler())
		mux.HandleFunc("/api/auth/status", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"setup_required": required})
		})
		server := httptest.NewServer(mux)
		report, err := FirstRun(context.Background(), FirstRunOptions{BaseURL: server.URL})
		server.Close()
		if err != nil || report.SetupRequired != required {
			t.Errorf("want %v: %+v %v", required, report, err)
		}
	}
}
