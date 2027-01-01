CREATE TABLE approvals (
 id text PRIMARY KEY,
 recommendation_id bigint NOT NULL,
 status text NOT NULL CHECK (status IN ('pending','approved','rejected','cancelled','expired','stale')),
 created_at timestamptz NOT NULL,
 payload jsonb NOT NULL
);
CREATE UNIQUE INDEX approvals_one_pending ON approvals(recommendation_id) WHERE status='pending';
CREATE INDEX approvals_recent ON approvals(created_at DESC,id);
