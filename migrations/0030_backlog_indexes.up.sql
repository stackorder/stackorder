CREATE INDEX runs_open_idx ON runs (mode, status, created_at)
    WHERE status IN ('pending', 'planning', 'applying') OR (mode = 'apply' AND status = 'planned');
CREATE INDEX run_stacks_in_flight_idx ON run_stacks (mode, status, started_at)
    WHERE status IN ('planning', 'applying');
