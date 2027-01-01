CREATE TABLE evaluation_runs (
 id text PRIMARY KEY,
 scope_key text NOT NULL,
 state text NOT NULL CHECK (state IN ('pending','running','succeeded','partial','failed')),
 next_run timestamptz NOT NULL,
 created_at timestamptz NOT NULL,
 payload jsonb NOT NULL
);
CREATE UNIQUE INDEX evaluation_scope_active ON evaluation_runs(scope_key)
 WHERE state IN ('pending','running');
CREATE INDEX evaluation_runs_due ON evaluation_runs(next_run,id)
 WHERE state IN ('pending','running');
CREATE INDEX evaluation_runs_recent ON evaluation_runs(created_at DESC,id);
