CREATE TABLE freezes (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    repo_id       bigint REFERENCES repos (id) ON DELETE CASCADE,
    reason        text NOT NULL CHECK (char_length(reason) BETWEEN 1 AND 500),
    include_drift boolean NOT NULL DEFAULT false,
    created_by    text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz,
    lifted_by     text NOT NULL DEFAULT '',
    lifted_at     timestamptz
);

CREATE UNIQUE INDEX freezes_one_active_per_scope ON freezes ((COALESCE(repo_id, 0))) WHERE lifted_at IS NULL;

ALTER TABLE dispatches ADD COLUMN held_at timestamptz;
