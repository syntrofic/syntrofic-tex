-- +goose Up
CREATE TABLE syntrofic_tex.project_mcp_limits (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    tool text NOT NULL,
    started_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    used integer NOT NULL DEFAULT 1,
    PRIMARY KEY (project_id, user_id, tool)
);
CREATE INDEX project_mcp_limits_user_idx ON syntrofic_tex.project_mcp_limits(user_id);

-- +goose Down
DROP TABLE syntrofic_tex.project_mcp_limits;
