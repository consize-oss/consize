-- Optional email (CON-88). The SMTP password and every waiting message are
-- encrypted with the identity key, which is held outside the database.
CREATE TABLE email_settings (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    host text NOT NULL,
    port integer NOT NULL CHECK (port BETWEEN 1 AND 65535),
    encryption text NOT NULL CHECK (encryption IN ('starttls', 'tls')),
    username text NOT NULL DEFAULT '',
    credential_key_id text,
    sealed_credential bytea,
    sender_name text NOT NULL DEFAULT '',
    sender_address text NOT NULL,
    ca_certificate text NOT NULL DEFAULT '',
    timeout_ms integer NOT NULL CHECK (timeout_ms > 0),
    updated_at timestamptz NOT NULL,
    CONSTRAINT email_settings_credential CHECK ((sealed_credential IS NULL) = (credential_key_id IS NULL) AND (sealed_credential IS NULL) = (username = ''))
);

CREATE TABLE email_status (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    last_accepted_at timestamptz,
    last_failure_at timestamptz,
    failure_reason text NOT NULL DEFAULT ''
);
INSERT INTO email_status (singleton) VALUES (true);

-- A message holds links that work, so it is removed as soon as it is finished.
-- What remains is when it ended and why.
CREATE TABLE email_messages (
    id text PRIMARY KEY CHECK (id ~ '^[A-Za-z0-9._-]{1,128}$'),
    purpose text NOT NULL CHECK (purpose IN ('email_verification', 'invitation', 'password_reset', 'security_notice')),
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'accepted', 'failed')),
    key_id text,
    sealed_message bytea,
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL,
    finished_at timestamptz,
    failure_reason text NOT NULL DEFAULT '',
    CONSTRAINT email_messages_content CHECK ((state = 'queued') = (sealed_message IS NOT NULL) AND (sealed_message IS NULL) = (key_id IS NULL)),
    CONSTRAINT email_messages_finished CHECK ((state = 'queued') = (finished_at IS NULL))
);
CREATE INDEX email_messages_due ON email_messages(next_attempt_at) WHERE state = 'queued';
