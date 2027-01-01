-- The one OIDC provider (CON-89). The client secret is either sealed with a key
-- held outside the database or named by an environment variable; it is never
-- stored in the clear. revision identifies the connection settings, and a
-- provider cannot be enabled unless a test sign-in succeeded with them.
CREATE TABLE sso_provider (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    display_name text NOT NULL,
    issuer_url text NOT NULL,
    client_id text NOT NULL,
    credential_key_id text,
    sealed_credential bytea,
    credential_env text,
    scopes text[] NOT NULL DEFAULT '{}',
    group_claim text NOT NULL DEFAULT '',
    ca_certificate text NOT NULL DEFAULT '',
    uninvited_access text NOT NULL CHECK (uninvited_access IN ('deny', 'default_role')),
    default_role text NOT NULL CHECK (default_role IN ('viewer', 'operator')),
    enabled boolean NOT NULL DEFAULT false,
    revision bigint NOT NULL CHECK (revision > 0),
    tested_revision bigint,
    tested_at timestamptz,
    tested_callback text NOT NULL DEFAULT '',
    -- A digest of the secret read from the environment when it was tested.
    tested_credential bytea,
    -- The public address it was enabled for. A test at a new address does not
    -- turn it back on.
    enabled_callback text NOT NULL DEFAULT '',
    -- Set once the provider has been enabled, to tell disabled from never enabled.
    enabled_at timestamptz,
    updated_at timestamptz NOT NULL,
    CONSTRAINT sso_provider_one_credential CHECK ((sealed_credential IS NULL) = (credential_key_id IS NULL) AND (sealed_credential IS NULL OR credential_env IS NULL)),
    CONSTRAINT sso_provider_enabled_needs_test CHECK (NOT enabled OR tested_revision IS NOT DISTINCT FROM revision)
);

-- An administrator's test sign-in in progress. Only a hash of state is kept,
-- the row is removed when it is used, and it is bound to the session that
-- started it.
CREATE TABLE sso_test_attempts (
    state_hash bytea PRIMARY KEY CHECK (octet_length(state_hash) = 32),
    session_id uuid NOT NULL REFERENCES auth_sessions(id) ON DELETE CASCADE,
    nonce text NOT NULL,
    code_verifier text NOT NULL,
    revision bigint NOT NULL,
    callback_url text NOT NULL,
    expires_at timestamptz NOT NULL
);
