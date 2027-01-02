# Email delivery

Consize sends email through the installation's own SMTP server. How to set it up is
in [Configuration](../reference/configuration.md#email). The code is in
`internal/email`; settings and the queue are in PostgreSQL.

## How a message is sent

1. A feature calls `Mailer.Queue`. The message is encrypted and stored, and the
   request returns. It takes the same time whether or not the mail server answers.
2. A worker in every API server claims one message for two minutes, sends it and
   records the result.
3. The content is deleted as soon as the message is finished. The purpose, time and
   reason stay for 30 days.

| Result | What happens |
| --- | --- |
| The mail server accepted it | Finished |
| The mail server refused this message | Finished, and recorded as `email.delivery_failed` |
| Anything else, such as an outage or a wrong password | Tried again after 30 seconds, 2, 8 and 32 minutes, then recorded as failed |
| Its link expires first | Not sent, and recorded as failed with `expired` |

"Accepted" means that the mail server took the message. Consize cannot see whether
it reached an inbox, so nothing in the product says "delivered".

## Duplicates

Queueing an ID twice within 30 days sends one message, and only one worker at a time
can hold a message. One case remains: the mail server accepts a message, and the
process dies or the connection drops before Consize records it. The message is then
sent again with the same `Message-ID`, which many mail systems recognise. Write
messages so that a second copy does no harm.

## Adding a message

- Give `Queue` an ID that stays the same for the same event, such as the ID of the
  one-time token.
- Build links with `Mailer.Link` and put the secret in the fragment. Links use
  `auth.public_url` only, never the `Host` header, and any other link is refused.
- Pass values as `Content`. They are escaped, and a line break is refused, so a name
  cannot add a header or HTML.
- On `ErrNotConfigured` or `ErrNoPublicAddress`, offer the way that works without
  email. Nothing was queued.
- Do not tell a signed-out caller whether a message was queued.

## What is kept private

- The SMTP password is encrypted and bound to its host, port and username. Changing
  any of those, or the certificate authority, needs the password again, so a saved
  password cannot be sent to another server.
- The password is never in a response, a log line or an audit event. The mail
  server's own replies are not shown or logged either, because they can repeat
  addresses or credentials. People see one of a few fixed reasons.
- Encryption is always required, except to a test server on the same machine that
  the deployment configuration allows.
- A test goes only to the administrator who asks for it.
