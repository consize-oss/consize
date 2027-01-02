package setup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/consize-oss/consize/internal/email"
	"github.com/consize-oss/consize/internal/passkey"
	"github.com/consize-oss/consize/internal/session"
	"github.com/consize-oss/consize/internal/sso"
	"github.com/consize-oss/consize/internal/store"
)

const (
	LayerEmail = "email"
	LayerSSO   = "sso"
)

// checkAccounts covers what people need to sign in. A check fails only when
// Consize would not start or would lock people out. An outside service that is
// down is a warning, so it never stops Consize from starting.
func (d *doctor) checkAccounts(ctx context.Context) {
	d.checkClientCredentials()
	deployed, emailErr := d.cfg.Email.Load()
	if emailErr != nil {
		d.add("email.settings", LayerEmail, Fail, emailErr.Error(), "correct the email section of the configuration, or remove it to run without email")
	}
	databaseURL := d.databaseURL()
	if deployed != nil && (!d.cfg.Auth.Enabled || databaseURL == "") {
		d.add("email.settings", LayerEmail, Fail, "the email section needs authentication and PostgreSQL", "turn on auth.enabled and set CONSIZE_DATABASE_URL, or remove the email section")
		deployed = nil
	}
	if !d.cfg.Auth.Enabled {
		return
	}
	origin := d.checkPublicAddress(ctx)
	saved, ring, keysOK := d.checkEncryptionKey(databaseURL != "")
	if databaseURL == "" {
		d.add("auth.accounts", LayerAuth, Warn, "accounts need PostgreSQL, so only API tokens can be used", "set CONSIZE_DATABASE_URL to let people sign in")
		return
	}
	if d.status["storage.schema"] != Pass {
		d.add("auth.setup", LayerAuth, Skip, "accounts not checked because the database is not ready", "")
		d.checkMailServer(ctx, deployed)
		return
	}
	cctx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	defer cancel()
	st, err := store.ViewPostgres(cctx, databaseURL)
	if err != nil {
		d.add("auth.setup", LayerAuth, Fail, "accounts cannot be read: "+scrub(err, databaseURL), "run `consize storage status` for details")
		return
	}
	defer st.Close()
	st.SetIdentityKeyring(ring)
	instance, err := st.GetIdentityInstance(cctx)
	switch {
	case err != nil:
		d.add("auth.setup", LayerAuth, Fail, "accounts cannot be read: "+scrub(err, databaseURL), "run `consize storage status` for details")
		return
	case instance.SetupCompletedAt == nil:
		d.add("auth.setup", LayerAuth, Warn, "there is no administrator yet", "create the first one with `consize setup-token`")
	default:
		d.add("auth.setup", LayerAuth, Pass, "setup is complete", "")
	}
	if keysOK {
		d.checkSealed(cctx, st)
	}
	d.checkPasskeys(cctx, st, origin)
	d.checkEmail(ctx, st, deployed, emailErr != nil)
	d.checkSSO(ctx, st, saved, origin)
}

func (d *doctor) databaseURL() string {
	if d.cfg.DatabaseURL != "" {
		return d.cfg.DatabaseURL
	}
	return d.opts.Getenv("CONSIZE_DATABASE_URL")
}

// checkPublicAddress returns the address browsers use, if one is set.
func (d *doctor) checkPublicAddress(ctx context.Context) string {
	transport, err := session.NewTransport(d.cfg.Auth)
	if err != nil {
		return "" // reported by checkAuth
	}
	origin := transport.PublicOrigin()
	u, _ := url.Parse(origin)
	switch {
	case origin == "":
		d.add("auth.address", LayerAuth, Warn, "auth.public_url is not set, so people can sign in only on this machine or through a port-forward; single sign-on and links in email stay off", "set auth.public_url to the HTTPS address people open")
	case u.Scheme == "http":
		d.add("auth.address", LayerAuth, Warn, origin+" works only on this machine or through a port-forward", "set auth.public_url to an HTTPS address if anyone else will use Consize")
	default:
		d.add("auth.address", LayerAuth, Pass, "the public address is "+origin, "")
	}
	if origin == "" || u.Scheme == "http" {
		d.add("auth.cookies", LayerAuth, Pass, "session cookies are in local mode: plain HTTP, accepted only on a loopback address", "")
		return origin
	}
	if d.cfg.Auth.TrustedProxies == nil {
		d.add("auth.cookies", LayerAuth, Warn, "HTTPS is recognised only from a proxy on this machine, because auth.trusted_proxies is not set; through any other proxy sign-in is refused", "list your proxy's address or range in auth.trusted_proxies")
	} else {
		d.add("auth.cookies", LayerAuth, Pass, "session cookies are Secure and tied to this host when a trusted proxy reports HTTPS", "")
	}
	d.checkCertificate(ctx, u)
	return origin
}

// checkCertificate makes only a TLS handshake. The address may not answer from
// this machine, or not until Consize is running, so nothing here is a failure.
func (d *doctor) checkCertificate(ctx context.Context, u *url.URL) {
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	cctx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	defer cancel()
	settings := &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12, RootCAs: d.opts.RootCAs}
	conn, err := (&tls.Dialer{Config: settings}).DialContext(cctx, "tcp", host)
	var untrusted *tls.CertificateVerificationError
	var plain tls.RecordHeaderError
	switch {
	case err == nil:
		_ = conn.Close()
		d.add("auth.https", LayerAuth, Pass, "HTTPS answers at "+u.Host+" with a valid certificate", "")
	case errors.As(err, &untrusted):
		d.add("auth.https", LayerAuth, Warn, "the certificate at "+u.Host+" is not accepted: "+certificateProblem(untrusted.Err), "renew or correct the certificate on your proxy or ingress")
	case errors.As(err, &plain):
		d.add("auth.https", LayerAuth, Warn, u.Host+" answers without HTTPS", "configure a certificate on your proxy or ingress")
	default:
		d.add("auth.https", LayerAuth, Warn, "HTTPS could not be checked: "+u.Host+" does not answer from this machine", "check the DNS name and your proxy or ingress; ignore this if the address is reachable only from elsewhere")
	}
}

func certificateProblem(err error) string {
	var name x509.HostnameError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	switch {
	case errors.As(err, &name):
		return "it is for another name"
	case errors.As(err, &authority):
		return "this machine does not trust who signed it"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "it has expired or is not valid yet"
	}
	return "it is not valid"
}

// configuredKeyring reads auth.encryption_keys the way the server does.
func (d *doctor) configuredKeyring() (*store.Keyring, error) {
	var keys []store.SecretKey
	for _, entry := range d.cfg.Auth.EncryptionKeys {
		value := d.opts.Getenv(entry.Env)
		if value == "" {
			return nil, fmt.Errorf("environment variable %s is not set", entry.Env)
		}
		key, err := store.SecretKeyFromBase64(entry.ID, value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Env, err)
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return store.NewKeyring(keys[0], keys[1:]...)
}

const keyRemedy = "use the key this installation was set up with; only for a new installation, create one with `openssl rand -base64 32`"

// checkEncryptionKey returns the keys that open the single sign-on secret, and
// those that open everything else. They differ when only the environment
// variable is used.
func (d *doctor) checkEncryptionKey(accounts bool) (configured, ring *store.Keyring, ok bool) {
	const id = "auth.encryption_key"
	configured, err := d.configuredKeyring()
	if err != nil {
		d.add(id, LayerAuth, Fail, "auth.encryption_keys cannot be used: "+err.Error(), keyRemedy)
		return nil, nil, false
	}
	// The server reads these even when auth.encryption_keys replaces them, and
	// does not start if they are wrong.
	if accounts {
		if ring, err = IdentityKeyring(d.opts.Getenv); err != nil {
			d.add(id, LayerAuth, Fail, "the encryption key cannot be used: "+err.Error(), keyRemedy)
			return nil, nil, false
		}
	}
	switch {
	case configured != nil:
		if d.opts.Getenv(IdentityPreviousKeyEnv) != "" {
			d.add(id, LayerAuth, Warn, IdentityPreviousKeyEnv+" is ignored because auth.encryption_keys is set", "list the older keys in auth.encryption_keys after the first one")
			return configured, configured, true
		}
		d.add(id, LayerAuth, Pass, fmt.Sprintf("the encryption key %q is set; keep a copy outside the database", configured.PrimaryID()), "")
		return configured, configured, true
	case ring != nil:
		d.add(id, LayerAuth, Warn, "the encryption key comes only from "+IdentityKeyEnv+", so a single sign-on client secret cannot be saved", fmt.Sprintf("add {\"id\": %q, \"env\": %q} to auth.encryption_keys", ring.PrimaryID(), IdentityKeyEnv))
	case accounts:
		d.add(id, LayerAuth, Warn, "no encryption key is set, so nobody can set up two-factor codes and an administrator cannot finish signing in", "create a key with `openssl rand -base64 32`, keep a copy outside the database, and name its variable in auth.encryption_keys")
	}
	return nil, ring, true
}

// checkPasskeys warns before a changed address takes effect. A passkey works
// only on the host name it was registered for.
func (d *doctor) checkPasskeys(ctx context.Context, st *store.Postgres, origin string) {
	const id = "auth.passkeys"
	site, _ := passkey.NewSite(origin)
	stale, err := st.PasskeysElsewhere(ctx, site.Host())
	if err != nil {
		d.add(id, LayerAuth, Warn, "passkeys could not be counted", "run `consize storage status` for details")
		return
	}
	if stale.Passkeys == 0 {
		return
	}
	where := "this address"
	if site != nil {
		where = site.Host()
	}
	registered := "another address"
	if len(stale.Hosts) > 0 {
		registered = strings.Join(stale.Hosts, ", ")
	}
	detail := fmt.Sprintf("passkeys registered for %s do not work at %s. Passkeys: %d. People: %d. People with no other factor: %d", registered, where, stale.Passkeys, stale.People, stale.WithoutAnother)
	remedy := "keep the earlier host name in auth.public_url, or ask these people to add a new passkey after signing in another way"
	if stale.WithoutAnother > 0 {
		remedy = "before changing auth.public_url, ask the people with no other factor to add an authenticator app or check their recovery codes"
	}
	d.add(id, LayerAuth, Warn, detail, remedy)
}

func (d *doctor) checkSealed(ctx context.Context, st *store.Postgres) {
	err := st.CheckSealedSecrets(ctx)
	if err == nil {
		return
	}
	var sealed *store.SealedKeyError
	if !errors.As(err, &sealed) {
		d.add("auth.sealed_data", LayerAuth, Fail, "encrypted account data could not be read", "run `consize storage status` for details")
		return
	}
	d.add("auth.sealed_data", LayerAuth, Fail, sealedProblem(sealed.KeyID, sealed.Err, "two-factor codes or waiting email"), "restore the original key; a new one cannot read existing data")
}

func sealedProblem(keyID string, err error, what string) string {
	switch {
	case errors.Is(err, store.ErrKeyMissing):
		return fmt.Sprintf("the database holds %s encrypted with key %q, but no key is set", what, keyID)
	case errors.Is(err, store.ErrKeyUnknown):
		return fmt.Sprintf("the database holds %s encrypted with key %q, which is not configured", what, keyID)
	case errors.Is(err, store.ErrKeyWrong):
		return fmt.Sprintf("key %q is not the one that encrypted %s in the database", keyID, what)
	}
	return what + " could not be read"
}

func (d *doctor) checkEmail(ctx context.Context, st *store.Postgres, deployed *email.Settings, broken bool) {
	if deployed != nil || broken {
		d.checkMailServer(ctx, deployed)
		return
	}
	saved, err := st.OpenEmailSettings(ctx)
	switch {
	case errors.Is(err, email.ErrNotConfigured):
		d.add("email.server", LayerEmail, Skip, "email is not set up; it is optional", "")
	case err != nil:
		d.add("email.server", LayerEmail, Warn, "the saved SMTP password cannot be read with the current encryption key", "restore the original key, or enter the SMTP password again")
	default:
		d.checkMailServer(ctx, &saved)
	}
}

// checkMailServer signs in to the mail server and sends nothing.
func (d *doctor) checkMailServer(ctx context.Context, settings *email.Settings) {
	if settings == nil {
		return
	}
	use := *settings
	use.Timeout = min(use.Timeout, d.opts.Timeout)
	err := email.Check(ctx, use)
	if err == nil {
		d.add("email.server", LayerEmail, Pass, "the mail server "+use.Host+" accepted the connection; no message was sent", "")
		return
	}
	reason := email.ReasonConnection
	var failed *email.SendError
	if errors.As(err, &failed) {
		reason = failed.Reason
	}
	problem := map[string][2]string{
		email.ReasonConnection:     {"cannot be reached", "check the host, the port and the network"},
		email.ReasonTimeout:        {"did not answer in time", "check the port and the encryption setting: 587 is usually starttls, 465 is tls"},
		email.ReasonCertificate:    {"has a certificate that is not trusted", "check the host name, or set the authority that signed it"},
		email.ReasonEncryption:     {"did not accept the chosen encryption", "587 is usually starttls, 465 is tls"},
		email.ReasonAuthentication: {"refused the username or password", "correct the username and password"},
	}[reason]
	if problem[0] == "" {
		problem = [2]string{"did not accept the connection", "check the mail server's log and the email settings"}
	}
	d.add("email.server", LayerEmail, Warn, "the mail server "+use.Host+" "+problem[0]+"; email will not be sent", problem[1])
}

// checkClientCredentials repeats what the server refuses at start.
func (d *doctor) checkClientCredentials() {
	reserved := map[string]bool{"": true, d.cfg.Email.PasswordEnv: true}
	for _, entry := range d.cfg.Auth.EncryptionKeys {
		reserved[entry.Env] = true
	}
	for _, entry := range d.cfg.Auth.Tokens {
		reserved[entry.TokenEnv] = true
	}
	for _, entry := range d.cfg.Auth.ClientCredentials {
		if reserved[entry.Env] || sso.ValidateIssuer(entry.Issuer, d.cfg.Auth.AllowLoopbackIssuer) != nil {
			d.add("sso.credentials", LayerSSO, Fail, fmt.Sprintf("auth.client_credentials: %q needs its own environment variable, used by nothing else, and an issuer", entry.Env), "correct the entry, or remove it if single sign-on is not used")
			return
		}
		reserved[entry.Env] = true
	}
}

func (d *doctor) checkSSO(ctx context.Context, st *store.Postgres, ring *store.Keyring, origin string) {
	const id = "sso.provider"
	cctx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	defer cancel()
	p, err := st.GetSSOProvider(cctx)
	if errors.Is(err, store.ErrNotFound) {
		d.add(id, LayerSSO, Skip, "single sign-on is not set up; it is optional", "")
		return
	}
	if err != nil {
		d.add(id, LayerSSO, Warn, "the single sign-on settings could not be read", "run `consize storage status` for details")
		return
	}
	var value string
	if p.CredentialEnv != "" {
		declared := false
		for _, entry := range d.cfg.Auth.ClientCredentials {
			declared = declared || entry.Env == p.CredentialEnv && entry.Issuer == p.IssuerURL
		}
		if !declared {
			d.add(id, LayerSSO, Warn, "auth.client_credentials does not list "+p.CredentialEnv+" for "+p.IssuerURL, "add the variable and its issuer to auth.client_credentials")
			return
		}
		if value = d.opts.Getenv(p.CredentialEnv); value == "" {
			d.add(id, LayerSSO, Warn, "the client secret variable "+p.CredentialEnv+" is not set", "set it before starting Consize")
			return
		}
	} else {
		opened, err := ring.Open(p.CredentialKeyID, p.SealedCredential, sso.CredentialContext(p.IssuerURL))
		if err != nil {
			d.add(id, LayerSSO, Warn, sealedProblem(p.CredentialKeyID, err, "the client secret"), "restore the original key in auth.encryption_keys, or enter the client secret again")
			return
		}
		value = string(opened)
	}
	client, err := sso.New(sso.Settings{Issuer: p.IssuerURL, ClientID: p.ClientID, Credential: value, Scopes: p.Scopes, CACertificate: p.CACertificate, AllowLoopback: d.cfg.Auth.AllowLoopbackIssuer})
	if err != nil {
		d.add(id, LayerSSO, Warn, "the single sign-on settings cannot be used", "check the issuer address and certificate in the single sign-on settings")
		return
	}
	if passed, results := client.Test(cctx); !passed {
		for _, result := range results {
			if result.Status == "failed" {
				d.add(id, LayerSSO, Warn, "the identity provider check "+result.Name+" failed: "+result.Message, "check the issuer address and that this machine can reach it")
			}
		}
		return
	}
	if p.Enabled && (origin == "" || !strings.HasPrefix(p.EnabledCallback, origin+"/")) {
		d.add(id, LayerSSO, Warn, "single sign-on was turned on for a different public address, so it is off now", "register the new callback address with your provider, then test and turn on single sign-on again")
		return
	}
	d.add(id, LayerSSO, Pass, "the identity provider at "+p.IssuerURL+" answers; only a test sign-in proves the client ID and secret", "")
}

// SetupRequired asks a running API whether it still needs its first
// administrator. It reports false when accounts are off or not available.
func SetupRequired(ctx context.Context, baseURL string, client *http.Client) (bool, error) {
	if client == nil {
		client = http.DefaultClient
	}
	var status struct {
		SetupRequired bool `json:"setup_required"`
	}
	err := apiClient{base: baseURL, http: client}.do(ctx, http.MethodGet, "/api/auth/status", nil, &status)
	return status.SetupRequired, err
}
