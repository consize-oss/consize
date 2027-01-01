-- Human accounts (CON-79). Every uniqueness and atomicity rule the
-- authentication design depends on is enforced here, not only by a prior read
-- in application code. No column holds a plaintext password, token or recovery
-- code: credentials are hashes and TOTP secrets are sealed with a key that
-- lives outside the database.

-- One row of instance-wide identity state. setup_completed_at never changes
-- once set, and local sign-in can be switched off only after a successful SSO
-- administrator sign-in has been recorded.
CREATE TABLE identity_instance (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    setup_completed_at timestamptz,
    local_sign_in_enabled boolean NOT NULL DEFAULT true,
    sso_verified_at timestamptz,
    sign_in_settings jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT identity_local_sign_in_needs_sso CHECK (local_sign_in_enabled OR sso_verified_at IS NOT NULL)
);
INSERT INTO identity_instance (singleton) VALUES (true);

CREATE FUNCTION identity_instance_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'identity instance state cannot be removed' USING ERRCODE = 'CN004';
    END IF;
    IF OLD.setup_completed_at IS NOT NULL AND NEW.setup_completed_at IS DISTINCT FROM OLD.setup_completed_at THEN
        RAISE EXCEPTION 'first-administrator setup is already complete' USING ERRCODE = 'CN002';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER identity_instance_guard BEFORE UPDATE OR DELETE ON identity_instance
FOR EACH ROW EXECUTE FUNCTION identity_instance_guard();

-- Users are disabled, never deleted, so audit references stay valid. The
-- normalized forms are computed by the application (Unicode NFKC, lower case);
-- the database keeps them unique and well formed.
CREATE TABLE users (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    username text NOT NULL,
    username_normalized text NOT NULL,
    email text NOT NULL,
    email_normalized text NOT NULL,
    email_verified_at timestamptz,
    display_name text NOT NULL DEFAULT '',
    role text NOT NULL CHECK (role IN ('viewer', 'operator', 'admin')),
    can_approve boolean NOT NULL DEFAULT false,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    disabled_at timestamptz,
    CONSTRAINT users_username_form CHECK (username_normalized ~ '^[a-z0-9][a-z0-9._-]{2,63}$'),
    CONSTRAINT users_email_form CHECK (email_normalized ~ '^[^@[:space:]]+@[^@[:space:]]+$' AND email_normalized = lower(email_normalized)),
    CONSTRAINT users_disabled_time CHECK ((status = 'disabled') = (disabled_at IS NOT NULL))
);

-- Usernames and email addresses share one namespace, so a username can never
-- equal, and so impersonate, another person's email address. The trigger keeps
-- the namespace in step with users, so no code path can bypass it.
CREATE TABLE user_identifiers (
    normalized text PRIMARY KEY,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    kind text NOT NULL CHECK (kind IN ('username', 'email')),
    UNIQUE (user_id, kind)
);

CREATE FUNCTION users_sync_identifiers() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO user_identifiers (normalized, user_id, kind) VALUES
            (NEW.username_normalized, NEW.id, 'username'),
            (NEW.email_normalized, NEW.id, 'email');
    ELSE
        IF NEW.username_normalized IS DISTINCT FROM OLD.username_normalized THEN
            UPDATE user_identifiers SET normalized = NEW.username_normalized WHERE user_id = NEW.id AND kind = 'username';
        END IF;
        IF NEW.email_normalized IS DISTINCT FROM OLD.email_normalized THEN
            UPDATE user_identifiers SET normalized = NEW.email_normalized WHERE user_id = NEW.id AND kind = 'email';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER users_sync_identifiers AFTER INSERT OR UPDATE OF username_normalized, email_normalized ON users
FOR EACH ROW EXECUTE FUNCTION users_sync_identifiers();

CREATE FUNCTION users_never_deleted() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'users are disabled, never deleted' USING ERRCODE = 'CN003';
END;
$$;
CREATE TRIGGER users_never_deleted BEFORE DELETE ON users
FOR EACH ROW EXECUTE FUNCTION users_never_deleted();

-- The last active administrator cannot be disabled or demoted. The check runs
-- after the change, so a single statement that touches several administrators
-- is judged on its final result, and it first takes a lock that serializes
-- every such change. A concurrent transaction therefore waits, then counts
-- again and sees the committed outcome of the first.
CREATE FUNCTION users_keep_an_administrator() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.role = 'admin' AND OLD.status = 'active' AND (NEW.role <> 'admin' OR NEW.status <> 'active') THEN
        PERFORM pg_advisory_xact_lock(7340290614118201);
        IF NOT EXISTS (SELECT 1 FROM users WHERE role = 'admin' AND status = 'active') THEN
            RAISE EXCEPTION 'the last active administrator cannot be disabled, demoted or removed' USING ERRCODE = 'CN001';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER users_keep_an_administrator AFTER UPDATE ON users
FOR EACH ROW EXECUTE FUNCTION users_keep_an_administrator();

-- A password hash is a PHC string such as $argon2id$v=19$m=...$salt$hash. The
-- store interface refuses anything else, and so does the database.
CREATE TABLE password_credentials (
    user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE RESTRICT,
    hash text NOT NULL CHECK (hash ~ '^\$[a-z0-9-]+(\$[^$[:space:]]+){2,}$'),
    changed_at timestamptz NOT NULL
);

-- A TOTP secret is stored only sealed (AES-GCM) under a key that lives outside
-- the database. A passkey stores its public key and signature counter.
CREATE TABLE mfa_factors (
    id uuid PRIMARY KEY,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    type text NOT NULL CHECK (type IN ('totp', 'passkey')),
    label text NOT NULL DEFAULT '',
    sealed_secret bytea,
    secret_key_id text,
    credential_id bytea,
    public_key bytea,
    sign_count bigint NOT NULL DEFAULT 0 CHECK (sign_count >= 0),
    confirmed_at timestamptz,
    last_used_at timestamptz,
    created_at timestamptz NOT NULL,
    CONSTRAINT mfa_factor_shape CHECK (
        (type = 'totp' AND sealed_secret IS NOT NULL AND octet_length(sealed_secret) >= 29 AND secret_key_id IS NOT NULL AND credential_id IS NULL AND public_key IS NULL)
        OR (type = 'passkey' AND sealed_secret IS NULL AND secret_key_id IS NULL AND credential_id IS NOT NULL AND public_key IS NOT NULL)
    )
);
CREATE INDEX mfa_factors_user ON mfa_factors(user_id);
CREATE UNIQUE INDEX mfa_factors_credential ON mfa_factors(credential_id) WHERE credential_id IS NOT NULL;

-- Each code is stored as a salted hash. Replacing a set revokes the codes that
-- are still unused.
CREATE TABLE recovery_codes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    set_id uuid NOT NULL,
    salt bytea NOT NULL CHECK (octet_length(salt) >= 16),
    code_hash bytea NOT NULL CHECK (octet_length(code_hash) = 32),
    created_at timestamptz NOT NULL,
    used_at timestamptz,
    revoked_at timestamptz
);
CREATE INDEX recovery_codes_user ON recovery_codes(user_id, set_id);

-- Only a SHA-256 hash of the session token is stored.
CREATE TABLE auth_sessions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    auth_method text NOT NULL CHECK (auth_method IN ('password', 'oidc')),
    mfa_state text NOT NULL CHECK (mfa_state IN ('not_required', 'pending', 'verified')),
    created_at timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL,
    idle_expires_at timestamptz NOT NULL,
    absolute_expires_at timestamptz NOT NULL,
    last_strong_auth_at timestamptz,
    revoked_at timestamptz,
    revoked_reason text,
    CONSTRAINT auth_sessions_revocation CHECK ((revoked_at IS NULL) = (revoked_reason IS NULL)),
    CONSTRAINT auth_sessions_expiry_order CHECK (idle_expires_at <= absolute_expires_at AND absolute_expires_at > created_at)
);
CREATE INDEX auth_sessions_user ON auth_sessions(user_id);
CREATE INDEX auth_sessions_absolute_expiry ON auth_sessions(absolute_expires_at);

-- An external identity is keyed by issuer and subject. Email is never the key.
CREATE TABLE external_identities (
    issuer text NOT NULL CHECK (issuer <> ''),
    subject text NOT NULL CHECK (subject <> ''),
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    linked_at timestamptz NOT NULL,
    PRIMARY KEY (issuer, subject)
);
CREATE INDEX external_identities_user ON external_identities(user_id);

-- Setup, invitation, email verification and password reset tokens. Only a
-- SHA-256 hash is stored. A token is consumed by a single conditional UPDATE,
-- so two simultaneous uses produce exactly one success.
CREATE TABLE one_time_tokens (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    purpose text NOT NULL CHECK (purpose IN ('setup', 'invitation', 'email_verification', 'password_reset')),
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    user_id uuid REFERENCES users(id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    used_at timestamptz,
    revoked_at timestamptz,
    CONSTRAINT one_time_tokens_expiry CHECK (expires_at > created_at),
    CONSTRAINT one_time_tokens_subject CHECK ((purpose IN ('email_verification', 'password_reset')) = (user_id IS NOT NULL))
);
CREATE UNIQUE INDEX one_time_tokens_one_live_setup ON one_time_tokens(purpose) WHERE purpose = 'setup' AND used_at IS NULL AND revoked_at IS NULL;
CREATE INDEX one_time_tokens_expiry ON one_time_tokens(expires_at);

CREATE TABLE invitations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email text NOT NULL,
    email_normalized text NOT NULL,
    role text NOT NULL CHECK (role IN ('viewer', 'operator', 'admin')),
    can_approve boolean NOT NULL DEFAULT false,
    invited_by uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'accepted', 'revoked')),
    token_id uuid REFERENCES one_time_tokens(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL,
    accepted_at timestamptz,
    accepted_user_id uuid REFERENCES users(id) ON DELETE RESTRICT,
    revoked_at timestamptz,
    CONSTRAINT invitations_accepted CHECK ((status = 'accepted') = (accepted_user_id IS NOT NULL AND accepted_at IS NOT NULL)),
    CONSTRAINT invitations_revoked CHECK ((status = 'revoked') = (revoked_at IS NOT NULL))
);
CREATE UNIQUE INDEX invitations_one_pending ON invitations(email_normalized) WHERE status = 'pending';
