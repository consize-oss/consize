package access

import (
	"strings"
	"testing"
	"time"
)

// recover runs the operator's command for an account and returns the one-time
// value it printed, if any.
func (i *installation) recover(account string, flags ...string) (string, error) {
	args := append([]string{"recover-administrator", "-config", i.config, "-reason", "phone and password lost", "-confirm", "recover " + account}, flags...)
	out, err := i.command(append(args, account)...).Output()
	return strings.TrimSpace(string(out)), err
}

// Journeys 7 and 8: the operator restores the only administrator from the
// command line. A new password alone never gets past the second factor.
func TestLostAdministrator(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	ada, before := i.firstAdministrator()
	complete := "/api/auth/password-reset/complete"
	reset := func(name string, flags ...string) (string, *person) {
		t.Helper()
		value, err := i.recover(ada.name, append(flags, "-reset-password")...)
		if err != nil || len(value) != 43 {
			t.Fatalf("recovery printed %d characters: %v", len(value), err)
		}
		next := &person{id: ada.id, name: ada.name, phrase: phrase(), secret: ada.secret}
		i.private[name], i.private[name+" password"] = value, next.phrase
		return value, next
	}

	// Without the confirmation, or for someone who is not an administrator,
	// nothing happens.
	if _, err := i.recover(ada.name, "-reset-password", "-confirm", "recover someone"); err == nil {
		t.Error("recovery ran without its confirmation")
	}
	oli := i.person("oliver", "operator", false)
	if _, err := i.recover(oli.name, "-reset-password"); err == nil {
		t.Error("recovery restored someone who is not an administrator")
	}
	if _, err := i.recover(oli.name, "-promote"); err == nil {
		t.Error("recovery promoted someone while an administrator is active")
	}
	before.want(200, "GET", "/api/resources", nil)

	// Only the password was lost. The factor is still needed.
	first, _ := reset("replaced reset value")
	before.refused("a session from before the recovery", 401, "session_expired", "GET", "/api/resources", nil)
	value, kept := reset("reset value")
	b := i.browser()
	b.refused("a replaced reset value", 400, "token_invalid", "POST", complete, map[string]string{"token": first, "password": phrase()})
	b.want(204, "POST", complete, map[string]string{"token": value, "password": kept.phrase})
	if b.session() != "" {
		t.Error("the reset signed someone in")
	}
	b.refused("a used reset value", 400, "token_invalid", "POST", complete, map[string]string{"token": value, "password": phrase()})
	b.refused("the lost password", 401, "invalid_credentials", "POST", "/api/auth/sign-in", map[string]string{"identifier": ada.name, "password": ada.phrase})
	if a := b.want(200, "POST", "/api/auth/sign-in", map[string]string{"identifier": ada.name, "password": kept.phrase}); a.body["state"] != "mfa_required" {
		t.Errorf("after the reset the session is %v", a.body["state"])
	}
	b.refused("before the second factor", 403, "mfa_required", "GET", "/api/resources", nil)
	b.refused("a recovery code from before", 401, "mfa_code_invalid", "POST", "/api/auth/mfa/recovery", map[string]string{"code": ada.codes[0]})
	i.pass(5 * time.Minute)
	kept.secret = ada.secret
	in := i.browser()
	in.signIn(kept)
	in.want(200, "GET", "/api/resources", nil)

	// The authenticator was lost too.
	value, back := reset("second reset value", "-clear-mfa")
	c := i.browser()
	c.want(204, "POST", complete, map[string]string{"token": value, "password": back.phrase})
	if a := c.want(200, "POST", "/api/auth/sign-in", map[string]string{"identifier": ada.name, "password": back.phrase}); a.body["state"] != "mfa_enrolment_required" {
		t.Errorf("without a factor the session is %v", a.body["state"])
	}
	c.refused("before a new factor", 403, "mfa_enrolment_required", "GET", "/api/resources", nil)
	c.enrol(back)
	session := c.want(200, "GET", "/api/auth/session", nil)
	if notices, _ := session.body["notices"].([]any); len(notices) == 0 {
		t.Error("administrators are not told about the recovery")
	}
	if a := c.want(200, "GET", "/api/audit", nil); !strings.Contains(a.text, "recovery.completed") {
		t.Error("the recovery is not in the audit trail")
	}
	// It is still the same installation, with setup closed.
	if _, err := i.setupValue(); err == nil {
		t.Error("recovery opened setup")
	}
	log := i.log.String()
	for name, value := range i.private {
		if strings.Contains(log, value) {
			t.Errorf("the %s is in the server log", name)
		}
	}
}
