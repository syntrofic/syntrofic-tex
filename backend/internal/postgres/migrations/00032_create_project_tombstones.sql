-- +goose Up
ALTER TABLE syntrofic_tex.projects
    ADD COLUMN deleted_at timestamptz,
    ADD COLUMN deleted_by text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL;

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

-- +goose Down
-- The old application cannot hide tombstones. A rollback must not expose
-- any retained deleted project to the user or to an existing share link.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM syntrofic_tex.projects WHERE deleted_at IS NOT NULL) THEN
        RAISE EXCEPTION 'project tombstones must be handled before removing their access boundary';
    END IF;
END
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION syntrofic_tex.project_membership_active(project text, subject text) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT NOT EXISTS (
        SELECT 1 FROM syntrofic_tex.project_guest_grants g
         WHERE g.project_id = project AND g.user_id = subject AND g.expires_at <= CURRENT_TIMESTAMP
    )
$$;
-- +goose StatementEnd
ALTER TABLE syntrofic_tex.projects DROP COLUMN deleted_by, DROP COLUMN deleted_at;
