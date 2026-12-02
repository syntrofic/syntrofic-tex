-- +goose Up
CREATE TABLE syntrofic_tex.review_tracking_settings (
    project_id text PRIMARY KEY REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    enabled jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(enabled) = 'object')
);

CREATE TABLE syntrofic_tex.review_changes (
    project_id text NOT NULL,
    document_id text NOT NULL,
    id text NOT NULL CHECK (id ~ '^[0-9a-f]{24}$'),
    ordinal integer NOT NULL CHECK (ordinal >= 0),
    author_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL,
    anchor_start text NOT NULL CHECK (octet_length(anchor_start) BETWEEN 1 AND 128),
    anchor_end text NOT NULL CHECK (octet_length(anchor_end) BETWEEN 1 AND 128),
    deleted_text text CHECK (deleted_text <> ''),
    PRIMARY KEY (project_id, document_id, id),
    FOREIGN KEY (project_id, document_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE syntrofic_tex.review_changes;
DROP TABLE syntrofic_tex.review_tracking_settings;
