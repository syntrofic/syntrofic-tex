-- +goose Up
CREATE TABLE syntrofic_tex.project_attachments (
    project_id text NOT NULL,
    entry_id text NOT NULL,
    git_hash text NOT NULL CHECK (git_hash ~ '^[0-9a-f]{40}$'),
    content_type text NOT NULL,
    content bytea,
    image_object_id text,
    PRIMARY KEY (project_id, entry_id),
    FOREIGN KEY (project_id, entry_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE CASCADE,
    CHECK ((content IS NOT NULL) <> (image_object_id IS NOT NULL)),
    CHECK (content IS NULL OR octet_length(content) <= 52428800),
    CHECK (image_object_id IS NULL OR image_object_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$')
);

CREATE TABLE syntrofic_tex.project_tags (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    name text NOT NULL CHECK (name <> ''),
    color text,
    UNIQUE (user_id, id),
    UNIQUE (user_id, name)
);

CREATE TABLE syntrofic_tex.project_tag_members (
    user_id text NOT NULL,
    tag_id text NOT NULL,
    project_id text NOT NULL,
    PRIMARY KEY (tag_id, project_id),
    FOREIGN KEY (user_id, tag_id) REFERENCES syntrofic_tex.project_tags(user_id, id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, user_id) REFERENCES syntrofic_tex.project_members(project_id, user_id) ON DELETE CASCADE
);
CREATE INDEX project_tag_members_by_project ON syntrofic_tex.project_tag_members (project_id, user_id);

-- +goose Down
DROP TABLE syntrofic_tex.project_tag_members;
DROP TABLE syntrofic_tex.project_tags;
DROP TABLE syntrofic_tex.project_attachments;
