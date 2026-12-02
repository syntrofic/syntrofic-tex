-- +goose Up
CREATE TABLE syntrofic_tex.review_threads (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (id ~ '^[0-9a-f]{24}$'),
    document_id text NOT NULL CHECK (document_id ~ '^[0-9a-f]{24}$'),
    anchor_start text NOT NULL CHECK (octet_length(anchor_start) BETWEEN 1 AND 128),
    anchor_end text NOT NULL CHECK (octet_length(anchor_end) BETWEEN 1 AND 128),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    creator_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    resolved_at timestamptz,
    resolver_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    PRIMARY KEY (project_id, id)
);
CREATE INDEX review_threads_by_document ON syntrofic_tex.review_threads(project_id, document_id);

CREATE TABLE syntrofic_tex.review_messages (
    project_id text NOT NULL,
    thread_id text NOT NULL,
    id text NOT NULL CHECK (id ~ '^[0-9a-f]{24}$'),
    author_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    content text NOT NULL CHECK (octet_length(content) BETWEEN 1 AND 32768),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    edited_at timestamptz,
    PRIMARY KEY (project_id, thread_id, id),
    FOREIGN KEY (project_id, thread_id) REFERENCES syntrofic_tex.review_threads(project_id, id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE syntrofic_tex.review_messages;
DROP TABLE syntrofic_tex.review_threads;
