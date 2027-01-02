# Durable storage and schema evolution

Consize uses PostgreSQL for production durable state. The API and worker may run as separate processes because they share one transactional database. The JSON `state_path` backend remains available for the single-process local lab and compatibility tests; it is not the production database.

## Configuration

Set `CONSIZE_DATABASE_URL` on both the API and worker. A `database_url` field is also accepted in local configuration, but production deployments should inject the value from a secret rather than commit it.

```sh
export CONSIZE_DATABASE_URL='postgres://consize@127.0.0.1:5432/consize?sslmode=require'
go run ./cmd/consize storage migrate
go run ./cmd/consize storage status
```

PostgreSQL storage commands have a 30-second operation timeout by default so a
stalled connection or migration lock cannot leave the CLI waiting forever. Use
`-timeout` to select a shorter or longer bounded duration when the environment
requires it, for example `storage status -timeout 10s`. Diagnostic JSON redacts
passwords found in connection URLs, keyword assignments, query parameters, and
structured error details; continue to treat the database URL itself as a secret.

Startup runs the same migration path before serving traffic or processing jobs. It fails closed if PostgreSQL cannot be reached, a migration checksum changed, the migration ledger has a gap, a migration fails, or the database is newer than the binary supports.

## Owned data

| Table | Purpose | Important relationships |
| --- | --- | --- |
| `resources` | Normalized infrastructure identity and observed state | Stable primary ID; unique provider identity |
| `recommendations` | Historical, evidence-backed proposals | Foreign key to resource |
| `actions` | Governed attempts to realize recommendations | Foreign keys to recommendation and resource; unique idempotency key |
| `action_events` | Append-only workflow and audit evidence | Foreign keys to action, recommendation, and resource |
| `jobs` | Recoverable apply, verify, and rollback work | Foreign keys to action, recommendation, and resource |
| `evaluation_runs` | Recommendation evaluation runs and per-resource outcomes | At most one active run per scope |
| `schema_migrations` | Applied migration name, version, checksum, and time | One immutable row per schema version |

JSON schema 12 and PostgreSQL migration 010 add evaluation runs. Both are additive. An older binary will not open an upgraded store.

Plugins do not own or alter core tables. Plugin-specific values are serialized inside the versioned core contracts.

## Identity data

Human accounts are stored in PostgreSQL only. Migration `011_identity.sql` adds the tables, and the [authentication and access design](authentication-and-access-draft.md) and [ADR 0005](adr-0005-authentication-and-access.md) say how they are used. The migration uses `gen_random_uuid()`, which is built in from PostgreSQL 13. The integration tests run on PostgreSQL 17.

| Table | Holds |
| --- | --- |
| `users`, `user_identifiers` | Accounts and their normalized username and email, in one shared namespace |
| `password_credentials` | A password hash in PHC form, with its parameters |
| `mfa_factors` | Sealed TOTP secrets, and passkey public keys with their signature counters and host names |
| `passkey_challenges` | Passkey challenges waiting for an answer, each for one session |
| `recovery_codes` | Salted hashes of single-use recovery codes |
| `auth_sessions` | Session token hashes with idle and absolute expiry |
| `external_identities` | SSO identities, keyed by issuer and subject. One person has at most one per issuer |
| `sso_group_mappings` | The role and approval permission each provider group gives |
| `one_time_tokens`, `invitations` | Setup, invitation, email verification and password-reset tokens (hashes only) and invitations |
| `identity_instance` | One row: setup completion and sign-in settings |

The database enforces the rules that security depends on, so a code path that skips the store is refused too:

- A username and an email address are unique after Unicode NFKC and case folding, and share one namespace, so a username can never equal someone's email address. Usernames are ASCII only, which refuses look-alike letters from other scripts.
- A one-time token is consumed by one conditional `UPDATE`, so two simultaneous uses give one success. Only a SHA-256 hash is stored.
- Creating the first administrator, consuming the setup token and marking setup complete happen in one transaction. Setup can never be reopened, and only one setup token can be live at a time.
- The last active administrator cannot be disabled or demoted, including by two concurrent requests. Users are disabled, never deleted, so audit references stay valid.
- A password hash must be a PHC string, and session, token and recovery-code hashes must have the expected length. A plaintext value is refused by the store and by the database.
- Local sign-in can be switched off only after a successful SSO administrator sign-in has been recorded. While it is off, the last administrator is the last one linked to the provider.
- `users.access_source` is `manual` or `sso`, never both. An account whose groups decide its access cannot have a password.

### Backends

The memory and JSON-file backends do not hold identity records. `store.RequireIdentityStore` returns an error that names the fix (use the PostgreSQL store) when it is given one of them, and startup code that enables human accounts must stop on that error. Loopback developer mode, which needs no accounts, keeps working with every backend.

### Secret key

TOTP secrets are sealed with AES-256-GCM. The key lives outside the database and is bound to a key ID that is stored beside each sealed secret. The store reports a missing key, a key ID that is not in the keyring, and a key that cannot decrypt as three different errors, so the fix is clear. A sealed secret is also bound to its factor and user, so copying it onto another row makes it unreadable.

The server reads the key from `CONSIZE_IDENTITY_SECRET_KEY` (32 random bytes in base64), names it with `CONSIZE_IDENTITY_SECRET_KEY_ID` (default `primary`), and reads older keys from `CONSIZE_IDENTITY_PREVIOUS_SECRET_KEYS` as `id=base64` pairs separated by commas. See [Multi-factor authentication](multi-factor-authentication.md).

Keys can also be listed in `auth.encryption_keys`; see [Configuration](../reference/configuration.md#authentication). If that list is set, it is used and the environment variables above are not, so keep to one of the two.

The same key seals the SMTP password and messages waiting to be sent. See [Email delivery](email.md).

To rotate the key:

1. Generate a new 32-byte key with a new ID. Keep the old key.
2. Configure every API and worker process with the new key as primary and the old key as a previous key, then restart them all. Secrets sealed under the old key stay readable.
3. Call `RotateSecretKey`. It re-seals every TOTP secret, the SMTP password and waiting messages under the primary key in one transaction. If any secret cannot be opened, nothing changes. Running it again finds nothing to do.
4. Check that no row still names the old key: `SELECT count(*) FROM mfa_factors WHERE secret_key_id = '<old id>'` returns 0, and so does the same count of `credential_key_id` in `email_settings` and `key_id` in `email_messages`.
5. Remove the old key from the configuration and restart. Keep it in your secret store until a backup taken before the rotation is no longer needed, because that backup can only be opened with the old key.

### Backups hold sensitive records

A PostgreSQL backup now contains password hashes, session and token hashes, recovery-code hashes, sealed TOTP secrets, the sealed SMTP password, sealed waiting messages, passkey public keys and people's email addresses. Treat a backup as sensitive data: encrypt it, restrict who can read it, and do not copy it to a less protected environment. The secret key is not in the backup, so a restored database needs the same key (or the keys that sealed its secrets) before TOTP sign-in works. Restoring an old backup also restores old sessions; revoke them if the backup is older than a known compromise.

`storage status` reports `users`, `sessions`, `mfa_factors` and `invitations` counts, and never any value.

### Cleanup

Expired tokens and sessions are removed by a background loop in the API process, once at start and then every hour. A token or session is kept for 24 hours after it expires, is used or is revoked, so a report that a link stopped working can still be diagnosed. The loop never touches audit events.

## Migration rules

Migration files live in `internal/store/migrations` and are embedded into the binary. Their numeric versions are contiguous and their SHA-256 checksums are recorded when applied.

1. Consize acquires a PostgreSQL advisory transaction lock so only one process migrates at a time.
2. It validates every previously applied migration name and checksum.
3. It applies each pending migration in order inside one database transaction.
4. It records the migration only after its SQL succeeds.
5. It commits the schema and ledger together.

Never edit an applied migration. Add the next numbered file. A destructive migration must document impact, backup, validation, rollback or forward-repair procedure, and the operator confirmation required before release.

Identifiers and historical references must survive migration. Do not drop and recreate production tables to make a migration pass.

## Transaction boundaries

Consize uses database transactions and row locks for operations that span related entities. In particular:

- action idempotency is enforced by a unique database constraint;
- recommendation and action transitions lock the current record before validation;
- creating or updating a job writes the job, workflow event, recommendation state, action state, and affected resource state in one transaction;
- foreign keys prevent actions, jobs, and audit events from referring to missing owners;
- a partial or failed transaction is rolled back and is never reported as successful.

The active-job index prevents two unresolved actions for the same resource. `manual_intervention` remains unresolved and continues to reserve that resource until an operator resolves it.

## Health and diagnostics

`GET /api/health` includes the backend, durability, current and target schema versions, migration status, migrations applied during startup, required indexes, and entity counts. It never returns the database URL or credentials.

## Upgrade procedure

1. Read the release migration notes and confirm that the current version is supported.
2. Create and verify a PostgreSQL backup.
3. Stop mutation workers or enter maintenance mode when the release requires it.
4. Run `consize storage migrate`, or allow one new instance to perform startup migration.
5. Check `consize storage status` and `/api/health`.
6. Start the remaining API and worker instances.
7. Exercise resource, recommendation, action, verification, and audit reads before reopening writes.

Do not start an older binary after a schema upgrade unless that release explicitly documents backward schema compatibility.

## Backup

Backups are PostgreSQL operations, not schema migrations. Use a credential with read access and store the artifact outside the application volume.

```sh
pg_dump --format=custom --no-owner --no-acl \
  --dbname="$CONSIZE_DATABASE_URL" \
  --file="consize-$(date -u +%Y%m%dT%H%M%SZ).dump"
```

Test restoration regularly. A dump that has never been restored is not sufficient recovery evidence.

## Restore

Restore into a new empty database first; do not overwrite the only copy of a failed database.

```sh
createdb consize_restore
pg_restore --exit-on-error --no-owner --no-acl \
  --dbname=consize_restore \
  consize-YYYYMMDDTHHMMSSZ.dump
```

Point a compatible Consize binary at the restored database, run `storage status`, and validate entity counts and a representative workflow before changing production connectivity.

## Reset

Reset is destructive and is not an upgrade or restore mechanism. For local development, drop and recreate the disposable database or schema with an explicit operator command. Production reset is unsupported; preserve required audit and incident evidence and follow the recovery procedure instead.

The file backend has a separate guarded reset command:

```sh
go run ./cmd/consize storage reset \
  -state ./.consize/local-state.json \
  -confirm 'ERASE LOCAL STATE'
```

It archives the previous file rather than silently deleting it.

## Validation evidence

The backend CI job starts an isolated, digest-pinned PostgreSQL service and tests fresh migration, upgrade from the previous schema fixture, migration-ledger rejection, constraints and indexes, idempotency, restart recovery, and the ordinary file-backend unit and race suites.
