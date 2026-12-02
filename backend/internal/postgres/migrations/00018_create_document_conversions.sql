-- +goose Up
CREATE TABLE syntrofic_tex.document_conversions (
    id uuid PRIMARY KEY,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    project_id text REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    format text NOT NULL CHECK (format IN ('docx', 'html', 'markdown')),
    download_name text NOT NULL,
    input bytea,
    artifact bytea,
    failure text NOT NULL DEFAULT '',
    expires_at timestamptz NOT NULL,
    CHECK (project_id IS NOT NULL OR format IN ('docx', 'markdown')),
    CHECK (num_nonnulls(input, artifact, nullif(failure, '')) = 1)
);
CREATE INDEX document_conversions_expiry ON syntrofic_tex.document_conversions(expires_at);

CREATE TABLE syntrofic_tex.document_conversion_limits (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    scope text NOT NULL,
    window_start timestamptz NOT NULL,
    hits integer NOT NULL CHECK (hits > 0),
    PRIMARY KEY (user_id, scope)
);

-- +goose Down
DROP TABLE syntrofic_tex.document_conversion_limits;
DROP TABLE syntrofic_tex.document_conversions;
