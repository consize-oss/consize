-- Local administrator recovery (CON-115).
--
-- A person's local sign-in can be allowed for a short time while it is off for
-- everyone else, so that an operator can restore access during an identity
-- provider outage. The row expires by itself; nothing needs to remove it.
CREATE TABLE local_sign_in_exceptions (
    user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE RESTRICT,
    granted_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    CONSTRAINT local_sign_in_exception_expiry CHECK (expires_at > granted_at)
);

-- A notice every active Instance administrator sees after signing in, until
-- they dismiss it. It says what was done to an account, never how.
CREATE TABLE administrator_notices (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind text NOT NULL CHECK (kind IN ('administrator_recovery')),
    subject_user_id uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    actions text[] NOT NULL,
    created_at timestamptz NOT NULL
);
CREATE INDEX administrator_notices_created ON administrator_notices(created_at);

CREATE TABLE administrator_notice_dismissals (
    notice_id uuid NOT NULL REFERENCES administrator_notices(id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    dismissed_at timestamptz NOT NULL,
    PRIMARY KEY (notice_id, user_id)
);
