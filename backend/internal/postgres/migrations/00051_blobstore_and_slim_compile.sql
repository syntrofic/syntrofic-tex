-- +goose Up
CREATE TABLE IF NOT EXISTS syntrofic_tex.blobs (
    sha256 text PRIMARY KEY CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    byte_size bigint NOT NULL CHECK (byte_size >= 0),
    touched_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS blobs_touched_at ON syntrofic_tex.blobs (touched_at);

-- +goose StatementBegin
DO $$
DECLARE
    rec record;
BEGIN
    FOR rec IN
        SELECT n.nspname, cls.relname, c.conname
          FROM pg_constraint c
          JOIN pg_class cls ON cls.oid = c.conrelid
          JOIN pg_namespace n ON n.oid = cls.relnamespace
         WHERE n.nspname = 'syntrofic_tex'
           AND cls.relname IN ('project_attachments', 'project_image_retirements', 'template_image_refs', 'templates')
           AND c.contype = 'c'
           AND (
               pg_get_constraintdef(c.oid) LIKE '%{8}(-%'
               OR pg_get_constraintdef(c.oid) LIKE '%[0-9a-f-]{36}%'
           )
    LOOP
        EXECUTE format('ALTER TABLE %I.%I DROP CONSTRAINT IF EXISTS %I', rec.nspname, rec.relname, rec.conname);
    END LOOP;
END $$;
-- +goose StatementEnd

ALTER TABLE syntrofic_tex.project_attachments
    ADD CONSTRAINT project_attachments_image_object_id_check
    CHECK (image_object_id IS NULL OR image_object_id ~ '^([0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{64})$');

ALTER TABLE syntrofic_tex.project_image_retirements
    ADD CONSTRAINT project_image_retirements_object_id_check
    CHECK (object_id ~ '^([0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{64})$');

ALTER TABLE syntrofic_tex.template_image_refs
    ADD CONSTRAINT template_image_refs_image_object_id_check
    CHECK (image_object_id ~ '^([0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{64})$');

ALTER TABLE syntrofic_tex.templates
    ADD CONSTRAINT templates_preview_object_id_check
    CHECK (preview_object_id ~ '^([0-9a-f-]{36}|[0-9a-f]{64})$'),
    ADD CONSTRAINT templates_thumbnail_object_id_check
    CHECK (thumbnail_object_id ~ '^([0-9a-f-]{36}|[0-9a-f]{64})$');

ALTER TABLE syntrofic_tex.compile_builds
    ADD COLUMN IF NOT EXISTS doc_paths text[],
    ADD COLUMN IF NOT EXISTS input_sha256 text CHECK (input_sha256 IS NULL OR input_sha256 ~ '^[0-9a-f]{64}$');
CREATE INDEX IF NOT EXISTS compile_builds_input_sha256 ON syntrofic_tex.compile_builds (input_sha256)
    WHERE input_sha256 IS NOT NULL;

ALTER TABLE syntrofic_tex.compile_artifacts
    ALTER COLUMN content DROP NOT NULL,
    ADD COLUMN IF NOT EXISTS byte_size bigint CHECK (byte_size IS NULL OR byte_size >= 0);
CREATE INDEX IF NOT EXISTS compile_artifacts_sha256 ON syntrofic_tex.compile_artifacts (sha256);

ALTER TABLE syntrofic_tex.compile_auxiliaries
    ALTER COLUMN files DROP NOT NULL,
    ADD COLUMN IF NOT EXISTS blob_sha256 text CHECK (blob_sha256 IS NULL OR blob_sha256 ~ '^[0-9a-f]{64}$'),
    ADD COLUMN IF NOT EXISTS byte_size bigint CHECK (byte_size IS NULL OR byte_size >= 0);
CREATE INDEX IF NOT EXISTS compile_auxiliaries_blob_sha256 ON syntrofic_tex.compile_auxiliaries (blob_sha256)
    WHERE blob_sha256 IS NOT NULL;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION syntrofic_tex.capture_project_history(target_project text) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    current_project syntrofic_tex.projects%ROWTYPE;
    changed_id text;
BEGIN
    SELECT * INTO current_project FROM syntrofic_tex.projects WHERE id = target_project;
    IF NOT FOUND OR EXISTS (
        SELECT 1 FROM syntrofic_tex.history_revisions
         WHERE project_id = target_project AND version = current_project.revision
    ) THEN
        RETURN;
    END IF;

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

    changed_id := NULLIF(current_setting('syntrofic_tex.changed_entry_id', true), '');
    IF changed_id IS NOT NULL AND current_project.revision > 1 THEN
        UPDATE syntrofic_tex.history_entries h
           SET until_version = current_project.revision
         WHERE h.project_id = target_project AND h.entry_id = changed_id AND h.until_version IS NULL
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
             git_hash, content_type, content, image_object_id, byte_size, content_sha256, linked_reference)
        SELECT e.project_id, e.id, current_project.revision, e.parent_id, e.kind, e.name, e.body, e.asset,
               e.version, e.created_at, a.git_hash, a.content_type, a.content, a.image_object_id, a.byte_size, a.content_sha256, e.linked_reference
          FROM syntrofic_tex.project_entries e
          LEFT JOIN syntrofic_tex.project_attachments a ON (a.project_id, a.entry_id) = (e.project_id, e.id)
         WHERE e.project_id = target_project AND e.id = changed_id
           AND NOT EXISTS (
               SELECT 1 FROM syntrofic_tex.history_entries h
                WHERE (h.project_id, h.entry_id) = (e.project_id, e.id) AND h.until_version IS NULL
           );
        RETURN;
    END IF;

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
         git_hash, content_type, content, image_object_id, byte_size, content_sha256, linked_reference)
    SELECT e.project_id, e.id, current_project.revision, e.parent_id, e.kind, e.name, e.body, e.asset,
           e.version, e.created_at, a.git_hash, a.content_type, a.content, a.image_object_id, a.byte_size, a.content_sha256, e.linked_reference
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

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION syntrofic_tex.capture_project_history(target_project text) RETURNS void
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
         git_hash, content_type, content, image_object_id, byte_size, content_sha256)
    SELECT e.project_id, e.id, current_project.revision, e.parent_id, e.kind, e.name, e.body, e.asset,
           e.version, e.created_at, a.git_hash, a.content_type, a.content, a.image_object_id, a.byte_size, a.content_sha256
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

DROP INDEX IF EXISTS syntrofic_tex.compile_auxiliaries_blob_sha256;
ALTER TABLE syntrofic_tex.compile_auxiliaries
    DROP COLUMN IF EXISTS byte_size,
    DROP COLUMN IF EXISTS blob_sha256;

DROP INDEX IF EXISTS syntrofic_tex.compile_artifacts_sha256;
ALTER TABLE syntrofic_tex.compile_artifacts
    DROP COLUMN IF EXISTS byte_size;

DROP INDEX IF EXISTS syntrofic_tex.compile_builds_input_sha256;
ALTER TABLE syntrofic_tex.compile_builds
    DROP COLUMN IF EXISTS input_sha256,
    DROP COLUMN IF EXISTS doc_paths;

DROP INDEX IF EXISTS syntrofic_tex.blobs_touched_at;
DROP TABLE IF EXISTS syntrofic_tex.blobs;
