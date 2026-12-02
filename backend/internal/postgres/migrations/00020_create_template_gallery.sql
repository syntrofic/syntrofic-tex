-- +goose Up
CREATE TABLE syntrofic_tex.templates (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    owner_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    source_project_id text REFERENCES syntrofic_tex.projects(id) ON DELETE SET NULL,
    name text NOT NULL UNIQUE CHECK (name <> ''),
    category text NOT NULL,
    language text NOT NULL,
    license text NOT NULL,
    author_markdown text NOT NULL,
    description_markdown text NOT NULL,
    version bigint NOT NULL DEFAULT 1 CHECK (version > 0),
    compiler text NOT NULL,
    image_name text NOT NULL,
    main_file text NOT NULL CHECK (main_file <> ''),
    source_snapshot bytea NOT NULL,
    pdf bytea NOT NULL,
    preview_object_id text NOT NULL CHECK (preview_object_id ~ '^[0-9a-f-]{36}$'),
    thumbnail_object_id text NOT NULL CHECK (thumbnail_object_id ~ '^[0-9a-f-]{36}$'),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX templates_category_updated ON syntrofic_tex.templates(category, updated_at, id);
CREATE INDEX templates_updated ON syntrofic_tex.templates(updated_at, id);
CREATE INDEX templates_name_sort ON syntrofic_tex.templates(lower(name), id);

-- +goose Down
DROP TABLE syntrofic_tex.templates;
