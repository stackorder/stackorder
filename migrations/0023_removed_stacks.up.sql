ALTER TABLE runs ADD COLUMN removed_stacks jsonb NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE stacks ADD COLUMN removed_with_resources boolean;
