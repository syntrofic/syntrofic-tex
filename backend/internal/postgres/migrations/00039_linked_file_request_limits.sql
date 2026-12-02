-- +goose Up
CREATE TABLE syntrofic_tex.linked_file_limits (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    action text NOT NULL CHECK (action IN ('create', 'refresh')),
    started_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    used integer NOT NULL DEFAULT 1 CHECK (used BETWEEN 1 AND 100),
    PRIMARY KEY (project_id, action)
);

-- +goose Down
DROP TABLE syntrofic_tex.linked_file_limits;
