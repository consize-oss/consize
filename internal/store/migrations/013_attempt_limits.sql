-- Counters that slow down guessing. Subjects are keyed hashes, because people
-- sometimes type a password where the username goes.
CREATE TABLE attempt_limit_key (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    hash_key bytea NOT NULL CHECK (octet_length(hash_key) = 32)
);
INSERT INTO attempt_limit_key (hash_key)
VALUES (sha256(convert_to(gen_random_uuid()::text || gen_random_uuid()::text || gen_random_uuid()::text, 'UTF8')));

CREATE TABLE attempt_limits (
    scope text NOT NULL,
    subject_hash bytea NOT NULL CHECK (octet_length(subject_hash) = 32),
    owner_hash bytea NOT NULL CHECK (octet_length(owner_hash) = 32),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_at timestamptz,
    blocked_until timestamptz,
    known_until timestamptz,
    reported boolean NOT NULL DEFAULT false,
    keep_until timestamptz NOT NULL,
    PRIMARY KEY (scope, subject_hash)
);
CREATE INDEX attempt_limits_owner ON attempt_limits(owner_hash);
CREATE INDEX attempt_limits_keep_until ON attempt_limits(keep_until);
