-- +goose Up
CREATE TABLE syntrofic_tex.users (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    issuer text NOT NULL,
    subject text NOT NULL,
    email text NOT NULL DEFAULT '',
    email_verified boolean NOT NULL DEFAULT false,
    first_name text NOT NULL DEFAULT '',
    last_name text NOT NULL DEFAULT '',
    display_name text NOT NULL DEFAULT '',
    username text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (issuer, subject)
);

CREATE TABLE syntrofic_tex.login_flows (
    state_hash bytea PRIMARY KEY CHECK (octet_length(state_hash) = 32),
    browser_hash bytea NOT NULL CHECK (octet_length(browser_hash) = 32),
    nonce text NOT NULL,
    verifier text NOT NULL,
    return_path text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX login_flows_expiration ON syntrofic_tex.login_flows (expires_at);

CREATE TABLE syntrofic_tex.sessions (
    token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at timestamptz NOT NULL
);
CREATE INDEX sessions_expiration ON syntrofic_tex.sessions (expires_at);
CREATE INDEX sessions_user_id ON syntrofic_tex.sessions (user_id);

-- +goose Down
DROP TABLE syntrofic_tex.sessions;
DROP TABLE syntrofic_tex.login_flows;
DROP TABLE syntrofic_tex.users;
