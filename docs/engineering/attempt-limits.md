# Attempt limits

Consize slows down guessing with waits that grow, not with lockouts. The rules
are in `internal/limit`; the counters are in PostgreSQL, so they survive a restart
and apply to every API server. What people see is in
[Roles and permissions](../reference/access.md#attempt-limits).

## How an attempt is counted

1. Before anything is checked, one transaction locks the counters for the request.
   If one is waiting, the request gets `429`. Otherwise all of them go up.
2. The password or token is checked.
3. A wrong guess stays counted. Anything else, such as a right password or an
   outage, is taken back.

Counting first means that requests sent together cannot all pass as the last free
attempt. A request that the caller abandons stays counted.

A right answer clears the count for that person and place. Shared counters only
lose the one attempt, so someone signing in does not hide an attack on them.

## Rules

`Free` is how many attempts can follow each other at once.

| Operation | Counter | Free | Wait | Used by |
|---|---|---|---|---|
| Password sign-in | Identifier and address | 5 | 30 s to 15 min | Now |
| | Identifier | 20 | 30 s to 15 min | Now |
| | Address | 50 | 10 s to 15 min | Now |
| Setup token | Address | 5 | 30 s to 15 min | Now |
| | Installation | 100 | 1 s | Now |
| Confirm identity, change password | Session | 5 | 30 s to 15 min | Now |
| | User | 20 | 30 s to 15 min | Now |
| TOTP, passkey and recovery code | Pending session | 5 | The session ends | Now for TOTP and recovery codes (CON-104); CON-105, CON-114 |
| | User | 10 | 30 s to 15 min | Now for TOTP and recovery codes (CON-104); CON-105, CON-114 |
| Invitation, email and reset links | Link | 20 | 30 s to 15 min | Reset links now; the rest with their tickets |
| | Address | 50 | 10 s to 15 min | The same |
| Creating a reset link | Administrator | 10 | 30 s to 15 min | Now |
| Reset and verification requests | Identifier | 3 | 1 min to 1 h | The tickets that send them |
| | Address | 50 | 10 s to 15 min | The same |
| SSO start and callback | Address | 50 | 10 s to 15 min | The SSO ticket |
| Connection tests | User | 10 | 10 s to 5 min | Email now; the SSO settings ticket |

Counting starts again after an hour without attempts. It is a day for MFA and
messages, and 15 minutes for connection tests.

A new flow calls `beginAttempt` with its rule before checking anything, then
`succeeded` or `dropped`. For MFA, end the pending session when an attempt fails
and the decision said `Last`.

## Why these numbers

- **Passwords.** A password has at least 15 characters and is not a common one.
  27 guesses in the first hour and 4 an hour after that find nothing useful, and
  five attempts cover a person who mistypes.
- **TOTP.** Someone at this step already has the password. They get at most 17
  guesses in the first hour and about 109 in the first day, however many sessions
  they open. With three of a million codes valid at a time, that is a chance of
  1 in 20,000 in the first hour and 1 in 3,000 in the first day.
  `TestMFAGuessesAreFew` holds these counts.
- **Addresses.** Offices share an address, so this limit is high, and right
  passwords do not count.
- **Setup tokens.** A token has 256 random bits and cannot be guessed. The
  installation limit bounds work and audit events. Its wait stays at a second, so
  that an attacker cannot keep the installer out.

## Attackers who want to lock someone out

Anyone can use up the 20 attempts on an account they know the name of. So an
address where the person signed in during the last 30 days skips the account and
address limits, and only its own 5 attempts count. From a new address the person
waits like everyone else. An administrator with access to the installation can run
`consize clear-sign-in-limit`.

A username and the email of the same account are counted separately. Sharing a
count would show that the two belong together, and so that the account exists. An
attacker who knows both gets twice the attempts.

## When the counters cannot be read

Every operation answers `503`, password sign-in included. The counters are in the
same database as accounts and sessions, so letting sign-in continue without them
would rarely help anyone and could only remove protection.

## What is stored

Each row holds a keyed hash of its subject, never a name or address, because people
sometimes type a password in the username field. The key is random for each
installation and is kept in the same database. It protects a partial export, not a
full copy of the database. Rows are removed once they no longer matter.
