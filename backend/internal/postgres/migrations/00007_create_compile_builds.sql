-- +goose Up
CREATE TABLE syntrofic_tex.compile_builds (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision > 0),
    input bytea NOT NULL,
    status text NOT NULL CHECK (status IN ('queued', 'running', 'success', 'failure',
        'stopped-on-first-error', 'timedout', 'terminated', 'error')),
    river_job_id bigint UNIQUE,
    attempt integer NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    started_at timestamptz,
    finished_at timestamptz
);
CREATE UNIQUE INDEX active_compile_build ON syntrofic_tex.compile_builds (project_id, user_id)
    WHERE status IN ('queued', 'running');
CREATE INDEX compile_builds_project ON syntrofic_tex.compile_builds (project_id, created_at DESC);

CREATE TABLE syntrofic_tex.compile_artifacts (
    build_id text NOT NULL REFERENCES syntrofic_tex.compile_builds(id) ON DELETE CASCADE,
    name text NOT NULL,
    content bytea NOT NULL,
    sha256 text NOT NULL,
    PRIMARY KEY (build_id, name)
);

-- +goose Down
DROP TABLE syntrofic_tex.compile_artifacts;
DROP TABLE syntrofic_tex.compile_builds;
