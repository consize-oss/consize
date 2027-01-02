-- Passkeys: what is needed to ask for one again, and the challenges that are
-- waiting for an answer.

-- relying_party is the host name a passkey was registered for. It works nowhere
-- else, so a changed public address is noticed by comparing it. Transports are
-- hints for the browser. An eligible passkey can be synced between devices.
ALTER TABLE mfa_factors
    ADD COLUMN relying_party text NOT NULL DEFAULT '',
    ADD COLUMN transports text[] NOT NULL DEFAULT '{}',
    ADD COLUMN backup_eligible boolean NOT NULL DEFAULT false,
    ADD COLUMN backed_up boolean NOT NULL DEFAULT false;

-- One open challenge for each session and purpose. Starting again replaces it,
-- and an answer removes it, so no challenge is answered twice.
CREATE TABLE passkey_challenges (
    session_id uuid NOT NULL REFERENCES auth_sessions(id) ON DELETE CASCADE,
    purpose text NOT NULL CHECK (purpose IN ('register', 'sign_in', 'confirm')),
    id uuid NOT NULL UNIQUE,
    challenge text NOT NULL CHECK (length(challenge) BETWEEN 22 AND 128),
    relying_party text NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (session_id, purpose)
);
