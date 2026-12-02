-- +goose Up
CREATE TABLE syntrofic_tex.history_revisions (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    version bigint NOT NULL CHECK (version >= 0),
    name text NOT NULL,
    root_doc_id text,
    main_bibliography_doc_id text,
    author_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    changed_at timestamptz NOT NULL,
    origin jsonb,
    PRIMARY KEY (project_id, version)
);

CREATE TABLE syntrofic_tex.history_entries (
    project_id text NOT NULL,
    entry_id text NOT NULL,
    since_version bigint NOT NULL,
    until_version bigint,
    parent_id text,
    kind text NOT NULL,
    name text NOT NULL,
    body text,
    asset text,
    doc_version bigint NOT NULL,
    created_at timestamptz NOT NULL,
    git_hash text,
    content_type text,
    content bytea,
    image_object_id text,
    PRIMARY KEY (project_id, entry_id, since_version),
    FOREIGN KEY (project_id, since_version)
        REFERENCES syntrofic_tex.history_revisions(project_id, version) ON DELETE CASCADE,
    CHECK (until_version IS NULL OR since_version < until_version)
);
CREATE UNIQUE INDEX current_history_entry ON syntrofic_tex.history_entries (project_id, entry_id)
    WHERE until_version IS NULL;
CREATE INDEX history_entries_by_revision ON syntrofic_tex.history_entries (project_id, since_version);
CREATE INDEX history_entries_by_ending ON syntrofic_tex.history_entries (project_id, until_version)
    WHERE until_version IS NOT NULL;
CREATE INDEX history_entries_by_hash ON syntrofic_tex.history_entries (project_id, git_hash)
    WHERE git_hash IS NOT NULL;

CREATE TABLE syntrofic_tex.history_labels (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    project_id text NOT NULL,
    version bigint NOT NULL,
    user_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    comment text NOT NULL CHECK (comment <> '' AND octet_length(comment) <= 512),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (project_id, version)
        REFERENCES syntrofic_tex.history_revisions(project_id, version) ON DELETE CASCADE
);
CREATE INDEX history_labels_by_version ON syntrofic_tex.history_labels (project_id, version);

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.capture_project_history(target_project text) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    current_project syntrofic_tex.projects%ROWTYPE;
BEGIN
    SELECT * INTO current_project FROM syntrofic_tex.projects WHERE id = target_project;
    IF NOT FOUND OR EXISTS (
        SELECT 1 FROM syntrofic_tex.history_revisions
         WHERE project_id = target_project AND version = current_project.revision
    ) THEN
        RETURN;
    END IF;

    -- Every newly created project starts with an empty tree at version zero.
    -- Imported existing databases start at their earliest available snapshot.
    IF current_project.revision = 1 THEN
        INSERT INTO syntrofic_tex.history_revisions (project_id, version, name, changed_at)
        VALUES (target_project, 0, current_project.name, current_project.last_updated)
        ON CONFLICT DO NOTHING;
    END IF;
    INSERT INTO syntrofic_tex.history_revisions
        (project_id, version, name, root_doc_id, main_bibliography_doc_id, author_id, changed_at, origin)
    VALUES (target_project, current_project.revision, current_project.name, current_project.root_doc_id,
            current_project.main_bibliography_doc_id, current_project.last_updated_by, current_project.last_updated,
            NULLIF(current_setting('syntrofic_tex.history_origin', true), '')::jsonb);

    -- Store each entry across all revisions in which it has the same value.
    -- Attachments keep their immutable private image references.
    UPDATE syntrofic_tex.history_entries h
       SET until_version = current_project.revision
     WHERE h.project_id = target_project AND h.until_version IS NULL
       AND NOT EXISTS (
           SELECT 1
             FROM syntrofic_tex.project_entries e
             LEFT JOIN syntrofic_tex.project_attachments a ON (a.project_id, a.entry_id) = (e.project_id, e.id)
            WHERE (e.project_id, e.id) = (h.project_id, h.entry_id)
              AND (e.parent_id, e.kind, e.name, e.version, e.asset, a.git_hash, a.image_object_id)
                  IS NOT DISTINCT FROM
                  (h.parent_id, h.kind, h.name, h.doc_version, h.asset, h.git_hash, h.image_object_id)
       );

    INSERT INTO syntrofic_tex.history_entries
        (project_id, entry_id, since_version, parent_id, kind, name, body, asset, doc_version, created_at,
         git_hash, content_type, content, image_object_id)
    SELECT e.project_id, e.id, current_project.revision, e.parent_id, e.kind, e.name, e.body, e.asset,
           e.version, e.created_at, a.git_hash, a.content_type, a.content, a.image_object_id
      FROM syntrofic_tex.project_entries e
      LEFT JOIN syntrofic_tex.project_attachments a ON (a.project_id, a.entry_id) = (e.project_id, e.id)
     WHERE e.project_id = target_project
       AND NOT EXISTS (
           SELECT 1 FROM syntrofic_tex.history_entries h
            WHERE (h.project_id, h.entry_id) = (e.project_id, e.id) AND h.until_version IS NULL
       );
END;
$$;
-- +goose StatementEnd

SELECT syntrofic_tex.capture_project_history(id) FROM syntrofic_tex.projects;

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.record_project_history() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM syntrofic_tex.capture_project_history(NEW.id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER record_project_history
AFTER INSERT OR UPDATE OF revision ON syntrofic_tex.projects
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION syntrofic_tex.record_project_history();

-- +goose Down
DROP TRIGGER record_project_history ON syntrofic_tex.projects;
DROP FUNCTION syntrofic_tex.record_project_history();
DROP FUNCTION syntrofic_tex.capture_project_history(text);
DROP TABLE syntrofic_tex.history_labels;
DROP TABLE syntrofic_tex.history_entries;
DROP TABLE syntrofic_tex.history_revisions;
