-- +goose Up
CREATE TABLE syntrofic_tex.project_guest_grants (
    project_id text NOT NULL,
    user_id text NOT NULL,
    cookie_hash bytea NOT NULL UNIQUE CHECK (octet_length(cookie_hash) = 32),
    link_kind text NOT NULL CHECK (link_kind IN ('modern', 'legacy-read', 'legacy-edit')),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, user_id),
    FOREIGN KEY (project_id, user_id) REFERENCES syntrofic_tex.project_members(project_id, user_id) ON DELETE CASCADE
);
CREATE INDEX project_guest_grants_expiration ON syntrofic_tex.project_guest_grants (expires_at);
CREATE INDEX project_guest_principal_cleanup ON syntrofic_tex.users (created_at, id)
    WHERE issuer = 'syntrofic:project-guest';

-- A grant can expire during a WebSocket connection, upload, or compile job.
CREATE FUNCTION syntrofic_tex.project_membership_active(project text, subject text) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT NOT EXISTS (
        SELECT 1 FROM syntrofic_tex.project_guest_grants g
         WHERE g.project_id = project AND g.user_id = subject AND g.expires_at <= CURRENT_TIMESTAMP
    )
$$;

-- +goose Down
DROP FUNCTION syntrofic_tex.project_membership_active(text, text);
DROP INDEX syntrofic_tex.project_guest_principal_cleanup;
DELETE FROM syntrofic_tex.project_members m USING syntrofic_tex.project_guest_grants g
WHERE (m.project_id,m.user_id) = (g.project_id,g.user_id);
DROP TABLE syntrofic_tex.project_guest_grants;
