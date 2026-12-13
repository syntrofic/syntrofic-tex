-- +goose Up
ALTER TABLE syntrofic_tex.project_attachments
    ADD COLUMN IF NOT EXISTS content_sha256 text
    CHECK (content_sha256 IS NULL OR content_sha256 ~ '^[0-9a-f]{64}$');

UPDATE syntrofic_tex.project_attachments
   SET content_sha256 = encode(sha256(content), 'hex')
 WHERE content_sha256 IS NULL AND content IS NOT NULL;

ALTER TABLE syntrofic_tex.history_entries
    ADD COLUMN IF NOT EXISTS byte_size bigint
    CHECK (byte_size IS NULL OR (byte_size >= 0 AND byte_size <= 52428800)),
    ADD COLUMN IF NOT EXISTS content_sha256 text
    CHECK (content_sha256 IS NULL OR content_sha256 ~ '^[0-9a-f]{64}$');

UPDATE syntrofic_tex.history_entries
   SET byte_size = coalesce(byte_size, octet_length(content)),
       content_sha256 = coalesce(content_sha256, encode(sha256(content), 'hex'))
 WHERE content IS NOT NULL AND (byte_size IS NULL OR content_sha256 IS NULL);

UPDATE syntrofic_tex.history_entries h
   SET byte_size = coalesce(h.byte_size, a.byte_size),
       content_sha256 = coalesce(h.content_sha256, a.content_sha256)
  FROM syntrofic_tex.project_attachments a
 WHERE a.project_id = h.project_id
   AND a.entry_id = h.entry_id
   AND a.git_hash IS NOT DISTINCT FROM h.git_hash
   AND a.image_object_id IS NOT DISTINCT FROM h.image_object_id
   AND (h.byte_size IS NULL OR h.content_sha256 IS NULL);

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

ALTER TABLE syntrofic_tex.history_entries
    DROP COLUMN IF EXISTS content_sha256,
    DROP COLUMN IF EXISTS byte_size;

ALTER TABLE syntrofic_tex.project_attachments
    DROP COLUMN IF EXISTS content_sha256;
