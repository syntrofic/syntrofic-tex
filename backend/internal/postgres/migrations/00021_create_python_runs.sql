-- +goose Up
CREATE TABLE syntrofic_tex.python_runs (
    id uuid PRIMARY KEY,
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    document_id text NOT NULL CHECK (document_id ~ '^[a-f0-9]{24}$'),
    status text NOT NULL CHECK (status IN ('queued','running','success','failure','error','terminated','timedout')),
    job_id bigint,
    input bytea,
    result jsonb,
    expires_at timestamptz NOT NULL
);
CREATE INDEX python_runs_expiry ON syntrofic_tex.python_runs (expires_at);
CREATE INDEX python_runs_active_user ON syntrofic_tex.python_runs (user_id) WHERE status IN ('queued','running');

CREATE TABLE syntrofic_tex.python_run_output (
    run_id uuid NOT NULL REFERENCES syntrofic_tex.python_runs(id) ON DELETE CASCADE,
    sequence bigint GENERATED ALWAYS AS IDENTITY,
    stream text NOT NULL CHECK (stream IN ('stdout','stderr','info')),
    content text NOT NULL,
    PRIMARY KEY (run_id, sequence)
);

CREATE TABLE syntrofic_tex.python_run_files (
    run_id uuid NOT NULL REFERENCES syntrofic_tex.python_runs(id) ON DELETE CASCADE,
    number integer NOT NULL CHECK (number >= 0),
    path text NOT NULL CHECK (path <> ''),
    content bytea NOT NULL,
    PRIMARY KEY (run_id, number),
    UNIQUE (run_id, path)
);

-- +goose Down
DROP TABLE syntrofic_tex.python_run_files;
DROP TABLE syntrofic_tex.python_run_output;
DROP TABLE syntrofic_tex.python_runs;
