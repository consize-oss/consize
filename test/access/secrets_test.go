package access

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/consize-oss/consize/internal/email/emailtest"
)

// Every secret that a person or Consize enters in any flow is looked for in
// the log, the audit trail, every readable answer, the mail, the command output
// and the database.
func TestSecretsStayPrivate(t *testing.T) {
	t.Parallel()
	i := install(t)
	i.start()
	ada, admin := i.firstAdministrator()
	hold := func(name string, b *browser) { i.private[name] = b.session() }
	hold("first session", admin)

	// Typed in the wrong place or wrongly.
	wrong := phrase()
	i.private["a wrong password"] = wrong
	visitor := i.browser()
	visitor.refused("a wrong password", 401, "invalid_credentials", "POST", "/api/auth/sign-in", map[string]string{"identifier": "ada", "password": wrong})
	visitor.send("POST", "/api/auth/setup", map[string]string{"token": wrong, "username": "eve", "email": "eve@example.com", "password": wrong})
	visitor.send("GET", "/api/resources", nil, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+wrong) })

	smtp := phrase()
	i.private["SMTP password"] = smtp
	mail := emailtest.Start(t, emailtest.Options{Username: "mailer", Password: smtp})
	admin.want(200, "PUT", "/api/settings/email", map[string]any{"host": "127.0.0.1", "port": mail.Port, "encryption": "starttls", "username": "mailer", "password": smtp,
		"sender_name": "Consize", "sender_address": "consize@example.com", "ca_certificate": mail.CA})
	if a := admin.send("POST", "/api/settings/email/test", map[string]any{}); a.status >= 300 {
		t.Fatalf("test email: %d %s", a.status, i.redacted(a.text))
	}
	for deadline := time.Now().Add(15 * time.Second); len(mail.Received()) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the test email did not arrive")
		}
	}
	i.enableSSO(admin)

	created := admin.want(201, "POST", "/api/service-credentials", map[string]any{"name": "pipeline", "permissions": []string{"read"}, "expires_at": time.Now().Add(time.Hour)})
	i.private["service credential"] = created.body["value"].(string)
	robot := i.browser()
	robot.send("GET", "/api/resources", nil, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+i.private["service credential"]) })

	lost := i.browser()
	lost.want(200, "POST", "/api/auth/sign-in", map[string]string{"identifier": "ada", "password": ada.phrase})
	lost.want(200, "POST", "/api/auth/mfa/recovery", map[string]string{"code": ada.codes[0]})
	hold("recovered session", lost)
	again := i.browser()
	again.signIn(ada)
	hold("last session", again)

	places := map[string]string{}
	operations, _ := served(t)
	var answers strings.Builder
	for _, o := range operations {
		if !o.write() {
			answers.WriteString(again.copy().send(o.method, o.path, nil).text)
		}
	}
	places["an API answer"] = answers.String()
	if !strings.Contains(places["an API answer"], "sign_in.") {
		t.Error("the audit trail was not among the answers")
	}
	for _, m := range mail.Received() {
		places["an email"] += m.Data
	}
	diagnosis, _ := i.command("doctor", "-config", i.config).CombinedOutput()
	places["the doctor output"] = string(diagnosis)
	if !strings.Contains(places["the doctor output"], "setup is complete") {
		t.Errorf("doctor did not look at the accounts: %s", i.redacted(string(diagnosis)))
	}
	rows, err := i.db.Query(context.Background(), `SELECT tablename FROM pg_tables WHERE schemaname = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if len(tables) < 20 {
		t.Fatalf("only %d tables", len(tables))
	}
	for _, name := range tables {
		var text string
		if err := i.db.QueryRow(context.Background(), `SELECT COALESCE(string_agg(t::text, E'\n'), '') FROM "`+name+`" t`).Scan(&text); err != nil {
			t.Fatal(err)
		}
		places["the table "+name] = text
	}
	i.stop() // so that the log is complete
	places["the server log"] = i.log.String()

	if len(i.private) < 20 {
		t.Fatalf("only %d secrets were followed", len(i.private))
	}
	for where, text := range places {
		for name, value := range i.private {
			if value == "" {
				t.Errorf("%s was not recorded", name)
				continue
			}
			for how, form := range map[string]string{"": value, " in hex": hex.EncodeToString([]byte(value)), " in base64": base64.RawStdEncoding.EncodeToString([]byte(value))} {
				if strings.Contains(text, form) {
					t.Errorf("the %s is in %s%s", name, where, how)
				}
			}
		}
	}
}
