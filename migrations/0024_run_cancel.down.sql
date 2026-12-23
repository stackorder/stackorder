ALTER TABLE runs DROP COLUMN cancel_interrupt;
ALTER TABLE runs DROP COLUMN cancel_settled_at;
ALTER TABLE runs DROP COLUMN cancelled_by;
UPDATE run_stacks SET status = 'skipped' WHERE status = 'cancelled';
ALTER TABLE run_stacks DROP CONSTRAINT run_stacks_status_check;
ALTER TABLE run_stacks ADD CONSTRAINT run_stacks_status_check
    CHECK (status IN ('pending', 'planning', 'planned', 'applying', 'applied', 'failed', 'blocked', 'noop', 'unconfirmed', 'unknown', 'skipped'));
UPDATE runs SET status = 'failed' WHERE status = 'cancelled';
ALTER TABLE runs DROP CONSTRAINT runs_status_check;
ALTER TABLE runs ADD CONSTRAINT runs_status_check
    CHECK (status IN ('pending', 'planning', 'planned', 'applying', 'applied', 'failed', 'unconfirmed', 'superseded'));
