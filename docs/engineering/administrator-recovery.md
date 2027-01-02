# Administrator recovery

An administrator can lose their password, their authenticator and their recovery
codes. Email may not be set up, or the identity provider may be down after local
sign-in was turned off. The operator of the installation then restores one
account with a local command. There is no web route for this, no support
backdoor, and first-administrator setup does not reopen.

## The command

```sh
consize recover-administrator \
  -reason "ticket 4711: phone lost, password unknown" \
  -confirm "recover sam" \
  -reset-password -clear-mfa \
  sam
```

It works on the database directly, so run it where Consize runs: on the host, or
in Kubernetes with `kubectl exec` or a one-off job that has the same environment
as the server. It needs what the server needs: the database settings
(`CONSIZE_DATABASE_URL` or `-config`) **and** the identity key
(`CONSIZE_IDENTITY_SECRET_KEY`). The key is only checked for being present and
well formed. It is there so that network access to the API, or a leaked database
password alone, is not enough. It works with the API, the mail server and the
identity provider down, as long as the database is up.

Choose at least one action. They are separate and can be combined:

| Flag | Effect |
|---|---|
| `-reset-password` | Prints a one-time value that sets a new password. It is random, works once, expires after 30 minutes and is never stored or logged. |
| `-clear-mfa` | Removes every second factor. An administrator must set one up at next sign-in, before anything else opens. |
| `-re-enable` | Turns a disabled account back on. Without it a disabled account is refused. |
| `-local-sign-in-for 1h` | Allows this one person to sign in with their password for up to 24 hours while local sign-in is off for everyone else. It ends by itself. |
| `-promote` | Makes the named account an administrator, only when **no** administrator is active. Never used to add a second one. |

Other flags: `-dry-run` shows the effect and changes nothing, `-operator` sets
the name to record, and `-timeout` bounds the wait for the database.

The account must already exist. The command never creates an account, and there
is no flag that takes a password: a permanent password never appears on a command
line or in shell history.

### What always happens

Whatever is chosen, a run ends the person's sessions and revokes their unused
reset values and recovery codes, so nothing from before the incident still works.

### Confirmation

`-confirm` must be exactly `recover <account>`, with the account written as on
the command line. A command copied from another incident does not run. A dry run
needs no confirmation.

### The reset value

The value is printed alone on standard output, so it can be piped to where the
person will use it, and everything else goes to standard error. It is spent at
`POST /api/auth/password-reset/complete` (the reset page arrives with CON-108).
Using it sets the password, ends every session, and gives **no** session. The
person then signs in and meets their second factor, or must set one up if it was
cleared. A later run revokes an earlier value, so only the newest works.

Whoever holds the value can set the password until it is used or expires, so
hand it to the person over a channel you trust and ask them to use it at once.
If the command is interrupted after the change but before the value is shown,
run it again: a repeat is safe and issues a new value.

### Who ran it

Consize cannot know who is at the keyboard. It records the name given with
`-operator`, or else the operating-system user, the host and, in Kubernetes,
`POD_NAME`. That name is **as supplied and not verified**: anyone who can run the
command can type any name. It is there for the audit trail of an honest operator,
not as proof of a person. The written reason is recorded the same way. Do not put
a secret in it.

## What is recorded

Each run writes `recovery.started` before it changes anything and then
`recovery.completed` in the same transaction as the change. A run that is
refused or fails writes `recovery.failed` with a stable reason code instead:
`unknown_account`, `setup_incomplete`, `not_administrator`,
`administrator_exists`, `account_disabled` or `failed`. If the start cannot be
written, nothing happens. If the completion cannot be written, the change is
rolled back. A run that is interrupted or repeated leaves the database as one
whole run or as none.

The events name the account by ID and list the actions. The operator name and the
written reason are details only Instance administrators see, like source
addresses. No event holds a value, a hash or a password.

A dry run writes nothing. It takes every step inside a transaction and rolls it
back, so what it prints is what a real run would do.

## Accounts managed by groups

If the provider's groups decide the account's access, a run that promotes it,
issues a reset value or allows local sign-in also takes it out of their control.
Its role is then managed in Consize. Otherwise the next single sign-on could
undo the recovery.

## What administrators see

After a run, every active Instance administrator sees a notice in their session
(`notices` on `GET /api/auth/session`) until they dismiss it
(`POST /api/auth/notices/{notice_id}/dismiss`). It says which account was
restored and what was done. It does not include the reason or the operator. A
person who became an administrator after the run is not shown it, and a notice is
dropped after 30 days.

Security notices by email need mail to be configured and arrive with CON-105.
Until then the notice and the audit history are the record.

## Local sign-in for one person

Local sign-in can be turned off for everyone once SSO has been verified. A run
with `-local-sign-in-for` lets the named person sign in with their password for
the time given. Everyone else still gets `feature_not_configured`, or, while an
exception exists, the same answer as a wrong password. The exception is a row
with an expiry and needs no clean-up job. The second factor is still required.

## Limits of this design

- Someone who controls the database and the identity key controls the
  installation. This command makes that control visible in the audit history, not
  impossible.
- It does not recover a lost identity key or database. Without the key, TOTP
  secrets cannot be opened; `-clear-mfa` lets the person set up new ones.
- The sign-in page does not offer a local form while local sign-in is off.
  Until CON-100 decides how, the person signs in through the API or a direct link.
