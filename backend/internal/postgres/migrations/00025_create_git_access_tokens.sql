-- +goose Up
CREATE TABLE syntrofic_tex.git_access_tokens (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    token_partial text NOT NULL CHECK (token_partial ~ '^olp_[a-zA-Z0-9]{4}$'),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP + interval '1 year',
    last_used_at timestamptz
);
CREATE INDEX git_access_tokens_user ON syntrofic_tex.git_access_tokens(user_id, created_at DESC, id DESC);

-- +goose Down
DROP TABLE syntrofic_tex.git_access_tokens;
