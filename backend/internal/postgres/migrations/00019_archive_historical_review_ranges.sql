-- +goose Up
CREATE TABLE syntrofic_tex.history_review_documents (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    document_id text NOT NULL,
    document_version bigint NOT NULL,
    updates bytea[] NOT NULL CHECK (cardinality(updates) > 0),
    PRIMARY KEY (project_id, document_id, document_version)
);

CREATE TABLE syntrofic_tex.history_review_ranges (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    document_id text NOT NULL,
    since_version bigint NOT NULL,
    until_version bigint,
    document_version bigint,
    comments jsonb NOT NULL CHECK (jsonb_typeof(comments) = 'array'),
    changes jsonb NOT NULL CHECK (jsonb_typeof(changes) = 'array'),
    PRIMARY KEY (project_id, document_id, since_version),
    FOREIGN KEY (project_id, document_id, document_version)
        REFERENCES syntrofic_tex.history_review_documents(project_id, document_id, document_version) ON DELETE CASCADE
        DEFERRABLE INITIALLY DEFERRED,
    CHECK (until_version IS NULL OR since_version < until_version),
    CHECK ((document_version IS NULL) = (comments = '[]'::jsonb AND changes = '[]'::jsonb))
);
CREATE UNIQUE INDEX current_history_review_range ON syntrofic_tex.history_review_ranges (project_id, document_id)
    WHERE until_version IS NULL;

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.capture_review_history(target_project text) RETURNS void
LANGUAGE sql AS $$
    WITH previous AS MATERIALIZED (
        SELECT document_id, document_version, comments, changes
          FROM syntrofic_tex.history_review_ranges WHERE project_id = target_project AND until_version IS NULL
    ), ids AS (
        SELECT document_id FROM syntrofic_tex.review_threads WHERE project_id = target_project
        UNION
        SELECT document_id FROM syntrofic_tex.review_changes WHERE project_id = target_project
        UNION
        SELECT document_id FROM previous WHERE document_version IS NOT NULL
    ), snapshot AS (
        SELECT e.id AS document_id, e.version AS document_version,
               coalesce(c.items, '[]'::jsonb) AS comments, coalesce(t.items, '[]'::jsonb) AS changes
          FROM ids
          JOIN syntrofic_tex.project_entries e ON e.project_id = target_project AND e.id = ids.document_id
          LEFT JOIN LATERAL (
              SELECT jsonb_agg(jsonb_build_object(
                  'id', a.id, 'anchor', jsonb_build_object('start', a.anchor_start, 'end', a.anchor_end),
                  'created', a.created_at, 'author', coalesce(a.creator_id, ''),
                  'resolved', a.resolved_at IS NOT NULL) ORDER BY a.created_at, a.id) AS items
                FROM syntrofic_tex.review_threads a
               WHERE (a.project_id, a.document_id) = (e.project_id, e.id)
          ) c ON true
          LEFT JOIN LATERAL (
              SELECT jsonb_agg(jsonb_build_object(
                  'id', a.id, 'anchor', jsonb_build_object('start', a.anchor_start, 'end', a.anchor_end),
                  'deleted', a.deleted_text, 'metadata', jsonb_build_object(
                      'user_id', coalesce(a.author_id, ''), 'ts', a.created_at)) ORDER BY a.ordinal) AS items
                FROM syntrofic_tex.review_changes a
               WHERE (a.project_id, a.document_id) = (e.project_id, e.id)
          ) t ON true
    ), pending AS MATERIALIZED (
        SELECT s.document_id,
               CASE WHEN s.comments <> '[]'::jsonb OR s.changes <> '[]'::jsonb THEN s.document_version END AS document_version,
               s.comments, s.changes
          FROM snapshot s
    ), changed AS MATERIALIZED (
        SELECT p.* FROM pending p
          LEFT JOIN previous b USING (document_id)
         WHERE (p.document_version, p.comments, p.changes) IS DISTINCT FROM
               (b.document_version, coalesce(b.comments, '[]'::jsonb), coalesce(b.changes, '[]'::jsonb))
    ), closed AS (
        UPDATE syntrofic_tex.history_review_ranges h
           SET until_version = p.revision
          FROM syntrofic_tex.projects p
         WHERE p.id = target_project AND h.project_id = p.id AND h.until_version IS NULL
           AND h.since_version < p.revision AND (
               EXISTS (SELECT 1 FROM changed c WHERE c.document_id = h.document_id)
               OR NOT EXISTS (
                   SELECT 1 FROM syntrofic_tex.project_entries e
                    WHERE (e.project_id, e.id) = (h.project_id, h.document_id)
               )
           )
        RETURNING document_id
    ), added AS (
        INSERT INTO syntrofic_tex.history_review_documents (project_id, document_id, document_version, updates)
        SELECT target_project, c.document_id, c.document_version, array_agg(u.payload ORDER BY u.sequence)
          FROM changed c
          JOIN syntrofic_tex.document_updates u ON (u.project_id, u.document_id) = (target_project, c.document_id)
         WHERE c.document_version IS NOT NULL
           AND NOT EXISTS (
               SELECT 1 FROM syntrofic_tex.history_review_documents h
                WHERE (h.project_id, h.document_id, h.document_version) = (target_project, c.document_id, c.document_version)
           )
         GROUP BY c.document_id, c.document_version
        ON CONFLICT DO NOTHING
        RETURNING document_id
    )
    INSERT INTO syntrofic_tex.history_review_ranges (project_id, document_id, since_version, document_version, comments, changes)
    SELECT target_project, c.document_id, p.revision, c.document_version, c.comments, c.changes
      FROM changed c JOIN syntrofic_tex.projects p ON p.id = target_project
      LEFT JOIN closed ON closed.document_id = c.document_id
      LEFT JOIN added ON added.document_id = c.document_id
    ON CONFLICT DO NOTHING;
$$;
-- +goose StatementEnd

SELECT syntrofic_tex.capture_review_history(id) FROM syntrofic_tex.projects;

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.record_review_history() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM syntrofic_tex.capture_review_history(NEW.id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER record_review_history
AFTER INSERT OR UPDATE OF revision ON syntrofic_tex.projects
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION syntrofic_tex.record_review_history();

-- +goose Down
DROP TRIGGER record_review_history ON syntrofic_tex.projects;
DROP FUNCTION syntrofic_tex.record_review_history();
DROP FUNCTION syntrofic_tex.capture_review_history(text);
DROP TABLE syntrofic_tex.history_review_ranges;
DROP TABLE syntrofic_tex.history_review_documents;
