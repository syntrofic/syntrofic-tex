-- +goose Up
CREATE TABLE syntrofic_tex.git_project_heads (
    project_id text PRIMARY KEY REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    branch text NOT NULL CHECK (branch IN ('main', 'master')),
    head text NOT NULL CHECK (head ~ '^[0-9a-f]{40}$' AND head <> repeat('0', 40)),
    revision bigint NOT NULL CHECK (revision > 0)
);

-- +goose Down
DROP TABLE syntrofic_tex.git_project_heads;
