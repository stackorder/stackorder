DROP INDEX IF EXISTS run_stacks_plan_run_idx;
ALTER TABLE run_stacks DROP COLUMN plan_run_attempt;
