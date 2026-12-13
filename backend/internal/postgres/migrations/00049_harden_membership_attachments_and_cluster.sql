-- +goose Up
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION syntrofic_tex.project_membership_active(project text, subject text) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM syntrofic_tex.projects p
        JOIN syntrofic_tex.project_members m ON m.project_id = p.id AND m.user_id = subject
        JOIN syntrofic_tex.users u ON u.id = m.user_id
         WHERE p.id = project AND p.deleted_at IS NULL AND NOT u.suspended
    ) AND NOT EXISTS (
        SELECT 1 FROM syntrofic_tex.project_guest_grants g
         WHERE g.project_id = project AND g.user_id = subject AND g.expires_at <= CURRENT_TIMESTAMP
    )
$$;
-- +goose StatementEnd

ALTER TABLE syntrofic_tex.project_attachments
    ADD COLUMN IF NOT EXISTS byte_size bigint CHECK (byte_size IS NULL OR (byte_size >= 0 AND byte_size <= 52428800));

UPDATE syntrofic_tex.project_attachments
   SET byte_size = octet_length(content)
 WHERE byte_size IS NULL AND content IS NOT NULL;

CREATE TABLE IF NOT EXISTS syntrofic_tex.realtime_cluster_events (
    id bigserial PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    origin text NOT NULL,
    project_id text NOT NULL,
    payload bytea NOT NULL
);

CREATE INDEX IF NOT EXISTS realtime_cluster_events_created ON syntrofic_tex.realtime_cluster_events (created_at);

-- +goose Down
DROP TABLE IF EXISTS syntrofic_tex.realtime_cluster_events;

ALTER TABLE syntrofic_tex.project_attachments
    DROP COLUMN IF EXISTS byte_size;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION syntrofic_tex.project_membership_active(project text, subject text) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM syntrofic_tex.projects p
        JOIN syntrofic_tex.project_members m ON m.project_id = p.id AND m.user_id = subject
         WHERE p.id = project AND p.deleted_at IS NULL
    ) AND NOT EXISTS (
        SELECT 1 FROM syntrofic_tex.project_guest_grants g
         WHERE g.project_id = project AND g.user_id = subject AND g.expires_at <= CURRENT_TIMESTAMP
    )
$$;
-- +goose StatementEnd
