CREATE TABLE merge_default_graphs (
    repo_id           bigint NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    pr_number         integer NOT NULL,
    merge_sha         text NOT NULL,
    previous_graph_id uuid REFERENCES graphs (id) ON DELETE CASCADE,
    recorded          boolean NOT NULL DEFAULT false,
    captured_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_id, pr_number, merge_sha)
);
