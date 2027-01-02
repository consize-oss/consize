-- A single sign-on in progress (CON-96). Only hashes of state and of the
-- browser's cookie are kept, and the row is removed when it is used.
CREATE TABLE sso_sign_in_attempts (
    state_hash bytea PRIMARY KEY CHECK (octet_length(state_hash) = 32),
    binding_hash bytea NOT NULL CHECK (octet_length(binding_hash) = 32),
    nonce text NOT NULL,
    code_verifier text NOT NULL,
    revision bigint NOT NULL,
    callback_url text NOT NULL,
    return_to text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX sso_sign_in_attempts_expiry ON sso_sign_in_attempts (expires_at);
