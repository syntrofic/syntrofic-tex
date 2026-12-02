-- +goose Up
CREATE TABLE syntrofic_tex.dropbox_accounts (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    account_id text NOT NULL UNIQUE CHECK (account_id <> ''),
    link_id text NOT NULL CHECK (length(link_id) = 43),
    refresh_token bytea NOT NULL,
    linked_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE syntrofic_tex.dropbox_flows (
    state_hash bytea PRIMARY KEY CHECK (octet_length(state_hash) = 32),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    session_hash bytea NOT NULL CHECK (octet_length(session_hash) = 32),
    verifier text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX dropbox_flows_expiry ON syntrofic_tex.dropbox_flows(expires_at);

CREATE TABLE syntrofic_tex.dropbox_flash (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    message_key text NOT NULL,
    detail text NOT NULL DEFAULT '',
    success boolean NOT NULL,
    expires_at timestamptz NOT NULL
);

CREATE TABLE syntrofic_tex.dropbox_jobs (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.dropbox_accounts(user_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 1,
    next_run timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    running_until timestamptz,
    running_token text,
    pending boolean NOT NULL DEFAULT true,
    failed boolean NOT NULL DEFAULT false
);
CREATE INDEX dropbox_jobs_ready ON syntrofic_tex.dropbox_jobs(next_run) WHERE pending;

CREATE TABLE syntrofic_tex.dropbox_projects (
    user_id text NOT NULL REFERENCES syntrofic_tex.dropbox_accounts(user_id) ON DELETE CASCADE,
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    folder_id text NOT NULL,
    folder_name text NOT NULL,
    revision bigint NOT NULL DEFAULT 0,
    files jsonb NOT NULL DEFAULT '{}',
    PRIMARY KEY (user_id, project_id),
    UNIQUE (user_id, folder_id)
);

CREATE TABLE syntrofic_tex.dropbox_manual_sync (
    user_id text NOT NULL REFERENCES syntrofic_tex.dropbox_accounts(user_id) ON DELETE CASCADE,
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    next_allowed_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, project_id)
);

-- +goose Down
DROP TABLE syntrofic_tex.dropbox_manual_sync;
DROP TABLE syntrofic_tex.dropbox_projects;
DROP TABLE syntrofic_tex.dropbox_jobs;
DROP TABLE syntrofic_tex.dropbox_flash;
DROP TABLE syntrofic_tex.dropbox_flows;
DROP TABLE syntrofic_tex.dropbox_accounts;
