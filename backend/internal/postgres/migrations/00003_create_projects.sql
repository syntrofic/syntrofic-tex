-- +goose Up
CREATE TABLE syntrofic_tex.projects (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    owner_id text NOT NULL REFERENCES syntrofic_tex.users(id),
    name text NOT NULL CHECK (name <> ''),
    compiler text NOT NULL DEFAULT 'pdflatex' CHECK (compiler IN ('pdflatex', 'latex', 'xelatex', 'lualatex')),
    image_name text NOT NULL DEFAULT '',
    spell_check_language text NOT NULL DEFAULT 'en_US',
    reference_format text NOT NULL DEFAULT 'bibtex' CHECK (reference_format IN ('bibtex', 'biblatex')),
    png2pdf boolean NOT NULL DEFAULT false,
    root_doc_id text,
    main_bibliography_doc_id text,
    last_updated_by text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    last_updated timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0)
);
CREATE INDEX projects_owner_id ON syntrofic_tex.projects (owner_id);

CREATE TABLE syntrofic_tex.project_members (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    role text NOT NULL CHECK (role IN ('owner', 'readAndWrite', 'readOnly', 'review')),
    archived boolean NOT NULL DEFAULT false,
    trashed boolean NOT NULL DEFAULT false,
    PRIMARY KEY (project_id, user_id)
);
CREATE INDEX project_members_user_id ON syntrofic_tex.project_members (user_id, project_id);
CREATE UNIQUE INDEX project_owner_membership ON syntrofic_tex.project_members (project_id) WHERE role = 'owner';

CREATE TABLE syntrofic_tex.project_entries (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (id ~ '^[0-9a-f]{24}$'),
    parent_id text,
    kind text NOT NULL CHECK (kind IN ('folder', 'doc', 'file')),
    name text NOT NULL CHECK (name <> '' AND name NOT IN ('.', '..') AND octet_length(name) <= 255
        AND NOT (name ~ '[[:cntrl:]]') AND strpos(name, '/') = 0 AND strpos(name, chr(92)) = 0),
    body text,
    asset text,
    version bigint NOT NULL DEFAULT 0 CHECK (version >= 0),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id, parent_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE CASCADE,
    UNIQUE (project_id, parent_id, name),
    CHECK (parent_id IS NOT NULL OR kind = 'folder'),
    CHECK (parent_id IS DISTINCT FROM id),
    CHECK ((kind = 'doc') = (body IS NOT NULL)),
    CHECK ((kind = 'file') = (asset IS NOT NULL))
);
CREATE UNIQUE INDEX project_root_folder ON syntrofic_tex.project_entries (project_id) WHERE parent_id IS NULL;

ALTER TABLE syntrofic_tex.projects
    ADD FOREIGN KEY (id, root_doc_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE SET NULL (root_doc_id),
    ADD FOREIGN KEY (id, main_bibliography_doc_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE SET NULL (main_bibliography_doc_id);

-- +goose Down
ALTER TABLE syntrofic_tex.projects DROP CONSTRAINT projects_id_root_doc_id_fkey;
ALTER TABLE syntrofic_tex.projects DROP CONSTRAINT projects_id_main_bibliography_doc_id_fkey;
DROP TABLE syntrofic_tex.project_entries;
DROP TABLE syntrofic_tex.project_members;
DROP TABLE syntrofic_tex.projects;
