ALTER TABLE run_stacks ADD COLUMN replan_after text[] NOT NULL DEFAULT '{}';
ALTER TABLE run_stacks ADD COLUMN replan_refused boolean NOT NULL DEFAULT false;
ALTER TABLE run_stacks ADD COLUMN source_run_id uuid;
