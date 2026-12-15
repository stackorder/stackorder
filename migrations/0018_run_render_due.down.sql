DROP INDEX IF EXISTS runs_render_due_idx;
ALTER TABLE runs DROP COLUMN render_due_at;
