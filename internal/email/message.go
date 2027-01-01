package email

import (
	"bytes"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"text/template"
	"time"
)

// Message is ready to send. ID stays the same when a message is tried again,
// so a mail system can recognise a duplicate.
type Message struct {
	ID      string `json:"id"`
	To      string `json:"to"`
	Subject string `json:"subject"`
	Text    string `json:"text"`
	HTML    string `json:"html"`
}

// Content is what a message says. Every value is treated as text and escaped.
type Content struct {
	Subject string
	// Lines are the paragraphs: why it was sent, then any detail.
	Lines []string
	// ButtonLabel and Link go together. Get Link from Mailer.Link.
	ButtonLabel string
	Link        string
	// Expires is when Link stops working.
	Expires time.Time
	// Unexpected says what to do if the person did not expect this message.
	Unexpected string
}

type rendered struct {
	Content
	Until string
	// Site is the installation's address, or empty.
	Site string
}

// There are no remote images or tracking.
var (
	textBody = template.Must(template.New("text").Parse(`{{.Subject}}
{{range .Lines}}
{{.}}
{{end}}{{if .Link}}
{{.ButtonLabel}}:
{{.Link}}
{{end}}{{if .Until}}
This link stops working at {{.Until}}.
{{end}}
{{.Unexpected}}

Sent by Consize{{if .Site}} at {{.Site}}{{end}}
`))
	htmlBody = htmltemplate.Must(htmltemplate.New("html").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>{{.Subject}}</title></head>
<body style="font-family:sans-serif;color:#1a1a1a;max-width:560px">
<h1 style="font-size:20px">{{.Subject}}</h1>
{{range .Lines}}<p>{{.}}</p>
{{end}}{{if .Link}}<p><a href="{{.Link}}">{{.ButtonLabel}}</a></p>
<p>Or open this address: {{.Link}}</p>
{{end}}{{if .Until}}<p>This link stops working at {{.Until}}.</p>
{{end}}<p>{{.Unexpected}}</p>
<p>Sent by Consize{{if .Site}} at {{.Site}}{{end}}</p>
</body></html>
`))
)

func render(id, to, site string, c Content) (Message, error) {
	values := append([]string{c.Subject, c.ButtonLabel, c.Link, c.Unexpected}, c.Lines...)
	for _, value := range values {
		if !printable(value, 2000) {
			return Message{}, errors.New("email content must be plain text without line breaks")
		}
	}
	if c.Subject == "" || len(c.Lines) == 0 || c.Unexpected == "" || (c.Link == "") != (c.ButtonLabel == "") || (c.Link == "") != c.Expires.IsZero() {
		return Message{}, errors.New("email content is incomplete")
	}
	data := rendered{Content: c, Site: site}
	if !c.Expires.IsZero() {
		data.Until = c.Expires.UTC().Format("15:04 UTC on 2 January 2006")
	}
	var text, html bytes.Buffer
	if err := errors.Join(textBody.Execute(&text, data), htmlBody.Execute(&html, data)); err != nil {
		return Message{}, err
	}
	return Message{ID: id, To: to, Subject: c.Subject, Text: text.String(), HTML: html.String()}, nil
}

// encode writes the message in the form SMTP carries. Names and subjects are
// encoded, so they cannot add a header.
func (m Message) encode(s Settings, sender, recipient string, now time.Time) ([]byte, error) {
	if !printable(m.Subject, 2000) || !printable(s.SenderName, 128) || !printable(m.ID, 128) {
		return nil, errors.New("a header contains control characters")
	}
	var out, parts bytes.Buffer
	body := multipart.NewWriter(&parts)
	for _, part := range []struct{ media, content string }{{"text/plain", m.Text}, {"text/html", m.HTML}} {
		w, err := body.CreatePart(textproto.MIMEHeader{"Content-Type": {part.media + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}})
		if err != nil {
			return nil, err
		}
		q := quotedprintable.NewWriter(w)
		if _, err := q.Write([]byte(strings.ReplaceAll(part.content, "\n", "\r\n"))); err != nil {
			return nil, err
		}
		if err := q.Close(); err != nil {
			return nil, err
		}
	}
	if err := body.Close(); err != nil {
		return nil, err
	}
	for _, header := range [][2]string{
		{"From", (&mail.Address{Name: s.SenderName, Address: sender}).String()},
		{"To", (&mail.Address{Address: recipient}).String()},
		{"Subject", mime.QEncoding.Encode("utf-8", m.Subject)},
		{"Date", now.UTC().Format(time.RFC1123Z)},
		{"Message-ID", "<" + m.ID + "@" + sender[strings.LastIndex(sender, "@")+1:] + ">"},
		{"Auto-Submitted", "auto-generated"},
		{"MIME-Version", "1.0"},
		{"Content-Type", "multipart/alternative; boundary=" + body.Boundary()},
	} {
		fmt.Fprintf(&out, "%s: %s\r\n", header[0], header[1])
	}
	out.WriteString("\r\n")
	out.Write(parts.Bytes())
	return out.Bytes(), nil
}
