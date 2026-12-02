-- +goose Up
CREATE TABLE syntrofic_tex.remote_git_credentials (
    provider text NOT NULL CHECK (provider IN ('github','gitlab','gitea')),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    sealed bytea NOT NULL CHECK (octet_length(sealed) >= 28),
    PRIMARY KEY (provider,user_id)
);

CREATE TABLE syntrofic_tex.remote_git_authorizations (
    state_hash bytea PRIMARY KEY CHECK (octet_length(state_hash) = 32),
    provider text NOT NULL CHECK (provider IN ('github','gitlab','gitea')),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    session_hash bytea NOT NULL CHECK (octet_length(session_hash) = 32),
    verifier text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX remote_git_authorization_expiry ON syntrofic_tex.remote_git_authorizations(expires_at);

CREATE TABLE syntrofic_tex.remote_git_projects (
    provider text NOT NULL CHECK (provider IN ('github','gitlab','gitea')),
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    repository text NOT NULL CHECK (repository <> ''),
    branch text NOT NULL CHECK (branch <> ''),
    sync_commit text CHECK (sync_commit ~ '^[0-9a-f]{40}$'),
    sync_revision bigint NOT NULL CHECK (sync_revision > 0),
    merge_status text NOT NULL CHECK (merge_status IN ('clean','conflict','diverged')),
    conflict_branch text,
    conflict_commit text CHECK (conflict_commit ~ '^[0-9a-f]{40}$'),
    conflict_revision bigint CHECK (conflict_revision > 0),
    PRIMARY KEY (provider,project_id),
    CHECK ((conflict_branch IS NULL) = (conflict_commit IS NULL)),
    CHECK ((conflict_revision IS NULL) = (conflict_commit IS NULL))
);

-- +goose Down
DROP TABLE syntrofic_tex.remote_git_projects;
DROP TABLE syntrofic_tex.remote_git_authorizations;
DROP TABLE syntrofic_tex.remote_git_credentials;
