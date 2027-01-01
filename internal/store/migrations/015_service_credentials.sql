-- Managed service credentials (CON-98). Only SHA-256 digests of the values are
-- stored; each value is 256 random bits, shown once. Rows are never deleted, so
-- audit references stay valid.
CREATE TABLE service_credentials (
    id text PRIMARY KEY CHECK (id ~ '^svc_[0-9a-f]{32}$'),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 128),
    purpose text NOT NULL DEFAULT '' CHECK (char_length(purpose) <= 512),
    permissions text[] NOT NULL CHECK (
        cardinality(permissions) > 0 AND permissions <@ ARRAY[
            'read', 'discovery.run', 'recommendations.review', 'changes.request',
            'changes.recover', 'policies.manage', 'integrations.manage']),
    current_hash bytea NOT NULL UNIQUE CHECK (octet_length(current_hash) = 32),
    -- The value replaced by the last rotation, which works until the overlap ends.
    previous_hash bytea UNIQUE CHECK (octet_length(previous_hash) = 32),
    previous_expires_at timestamptz,
    -- Who was given that value, so that it ends if they lose access.
    previous_issued_by uuid REFERENCES users(id),
    created_by uuid NOT NULL REFERENCES users(id),
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    rotated_by uuid REFERENCES users(id),
    rotated_at timestamptz,
    last_used_at timestamptz,
    revoked_at timestamptz,
    revoked_reason text,
    expiry_recorded_at timestamptz,
    CONSTRAINT service_credentials_previous CHECK (
        (previous_hash IS NULL) = (previous_expires_at IS NULL) AND (previous_hash IS NULL) = (previous_issued_by IS NULL))
);
CREATE INDEX service_credentials_created_by ON service_credentials(created_by);
CREATE INDEX service_credentials_rotated_by ON service_credentials(rotated_by);
