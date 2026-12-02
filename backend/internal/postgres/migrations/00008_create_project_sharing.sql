-- +goose Up
CREATE TABLE syntrofic_tex.project_invites (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    email text NOT NULL CHECK (email <> ''),
    role text NOT NULL CHECK (role IN ('readOnly', 'review', 'readAndWrite')),
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    expires_at timestamptz NOT NULL,
    UNIQUE (project_id, email)
);

CREATE TABLE syntrofic_tex.project_sharing_links (
    project_id text PRIMARY KEY REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    id text NOT NULL UNIQUE CHECK (id ~ '^[0-9a-f]{24}$'),
    role text CHECK (role IN ('readOnly', 'review', 'readAndWrite'))
);

CREATE TABLE syntrofic_tex.project_access_requests (
    project_id text NOT NULL,
    user_id text NOT NULL,
    role text NOT NULL CHECK (role IN ('review', 'readAndWrite')),
    requested_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (project_id, user_id),
    FOREIGN KEY (project_id, user_id) REFERENCES syntrofic_tex.project_members(project_id, user_id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE syntrofic_tex.project_access_requests;
DROP TABLE syntrofic_tex.project_sharing_links;
DROP TABLE syntrofic_tex.project_invites;
