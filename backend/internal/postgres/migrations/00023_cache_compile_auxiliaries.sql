-- +goose Up
ALTER TABLE syntrofic_tex.compile_builds ADD COLUMN auxiliary_key text;

CREATE TABLE syntrofic_tex.compile_auxiliaries (
    project_id text NOT NULL,
    user_id text NOT NULL,
    source_key text NOT NULL CHECK (source_key ~ '^[0-9a-f]{64}$'),
    files jsonb NOT NULL,
    PRIMARY KEY (project_id, user_id),
    FOREIGN KEY (project_id, user_id)
        REFERENCES syntrofic_tex.project_members (project_id, user_id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE syntrofic_tex.compile_auxiliaries;
ALTER TABLE syntrofic_tex.compile_builds DROP COLUMN auxiliary_key;
