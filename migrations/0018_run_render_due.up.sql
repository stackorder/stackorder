ALTER TABLE runs ADD COLUMN render_due_at timestamptz;
CREATE INDEX runs_render_due_idx ON runs (render_due_at) WHERE render_due_at IS NOT NULL;
