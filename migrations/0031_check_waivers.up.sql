CREATE TABLE check_waivers (
    run_id     uuid NOT NULL,
    stack_id   uuid NOT NULL,
    name       text NOT NULL,
    waived_by  text NOT NULL,
    reason     text NOT NULL DEFAULT '',
    summary    text NOT NULL DEFAULT '',
    verdict_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, stack_id, name),
    FOREIGN KEY (run_id, stack_id, name) REFERENCES checks (run_id, stack_id, name) ON DELETE CASCADE
);
