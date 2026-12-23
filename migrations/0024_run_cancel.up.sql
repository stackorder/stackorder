ALTER TABLE runs DROP CONSTRAINT runs_status_check;
ALTER TABLE runs ADD CONSTRAINT runs_status_check
    CHECK (status IN ('pending', 'planning', 'planned', 'applying', 'applied', 'failed', 'unconfirmed', 'superseded', 'cancelled'));
ALTER TABLE run_stacks DROP CONSTRAINT run_stacks_status_check;
ALTER TABLE run_stacks ADD CONSTRAINT run_stacks_status_check
    CHECK (status IN ('pending', 'planning', 'planned', 'applying', 'applied', 'failed', 'blocked', 'noop', 'unconfirmed', 'unknown', 'skipped', 'cancelled'));
ALTER TABLE runs ADD COLUMN cancelled_by text NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN cancel_settled_at timestamptz;
ALTER TABLE runs ADD COLUMN cancel_interrupt boolean NOT NULL DEFAULT false;
