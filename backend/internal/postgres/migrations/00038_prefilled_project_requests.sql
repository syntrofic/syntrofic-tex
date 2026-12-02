-- +goose Up
CREATE TABLE syntrofic_tex.open_in_resumes (
    token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    request jsonb NOT NULL,
    needs_confirmation boolean NOT NULL,
    expires_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP + interval '10 minutes'
);
CREATE INDEX open_in_resumes_expiry ON syntrofic_tex.open_in_resumes(expires_at);

CREATE TABLE syntrofic_tex.open_in_limits (
    scope bytea PRIMARY KEY CHECK (octet_length(scope) = 32),
    started_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    used integer NOT NULL DEFAULT 1 CHECK (used > 0)
);
CREATE INDEX open_in_limits_started ON syntrofic_tex.open_in_limits(started_at);

-- +goose Down
DROP TABLE syntrofic_tex.open_in_limits;
DROP TABLE syntrofic_tex.open_in_resumes;
