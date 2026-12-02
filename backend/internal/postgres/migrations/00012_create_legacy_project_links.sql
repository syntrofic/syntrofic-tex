-- +goose Up
CREATE TABLE syntrofic_tex.project_legacy_links (
    project_id text PRIMARY KEY REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    read_digest bytea NOT NULL UNIQUE CHECK (octet_length(read_digest) = 32),
    edit_digest bytea NOT NULL UNIQUE CHECK (octet_length(edit_digest) = 32),
    sealed_tokens bytea NOT NULL,
    enabled boolean NOT NULL DEFAULT true
);

CREATE TABLE syntrofic_tex.project_legacy_members (
    project_id text NOT NULL REFERENCES syntrofic_tex.project_legacy_links(project_id) ON DELETE CASCADE,
    user_id text NOT NULL,
    PRIMARY KEY (project_id, user_id),
    FOREIGN KEY (project_id, user_id) REFERENCES syntrofic_tex.project_members(project_id, user_id) ON DELETE CASCADE
);

-- +goose Down
DELETE FROM syntrofic_tex.project_members m USING syntrofic_tex.project_legacy_members l
WHERE m.project_id=l.project_id AND m.user_id=l.user_id;
DROP TABLE syntrofic_tex.project_legacy_members;
DROP TABLE syntrofic_tex.project_legacy_links;
