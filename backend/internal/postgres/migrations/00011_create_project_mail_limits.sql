-- +goose Up
CREATE TABLE syntrofic_tex.project_mail_limits (
    kind text NOT NULL,
    project_id text REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    started_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    used integer NOT NULL DEFAULT 1 CHECK (used > 0),
    UNIQUE NULLS NOT DISTINCT (kind, project_id, user_id),
    CHECK ((kind = 'invite' AND (project_id IS NULL) <> (user_id IS NULL))
        OR (kind = 'access-request' AND project_id IS NOT NULL AND user_id IS NOT NULL))
);

-- +goose Down
DROP TABLE syntrofic_tex.project_mail_limits;
