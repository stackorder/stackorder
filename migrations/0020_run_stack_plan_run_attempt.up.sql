ALTER TABLE run_stacks ADD COLUMN plan_run_attempt integer NOT NULL DEFAULT 0;
CREATE INDEX run_stacks_plan_run_idx ON run_stacks (plan_run_id, plan_run_attempt) WHERE plan_run_attempt > 0;
