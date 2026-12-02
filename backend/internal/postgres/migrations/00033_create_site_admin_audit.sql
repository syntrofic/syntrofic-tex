-- +goose Up
ALTER TABLE syntrofic_tex.users
    ADD COLUMN login_count bigint NOT NULL DEFAULT 0 CHECK (login_count >= 0),
    ADD COLUMN last_logged_in timestamptz,
    ADD COLUMN last_active timestamptz;

-- Older sign-ins kept only active sessions and the most recent identity update.
UPDATE syntrofic_tex.users u
   SET login_count = greatest(1, (SELECT count(*) FROM syntrofic_tex.sessions WHERE user_id = u.id)),
       last_logged_in = u.updated_at
 WHERE u.issuer <> 'syntrofic:project-guest';

CREATE TABLE syntrofic_tex.admin_audit_entries (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    target_type text NOT NULL CHECK (target_type IN ('user', 'project', 'template')),
    target_id text NOT NULL CHECK (target_id ~ '^[0-9a-f]{24}$'),
    operation text NOT NULL,
    initiator_id text NOT NULL,
    initiator_email text NOT NULL,
    timestamp timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    info jsonb
);
CREATE INDEX admin_audit_target ON syntrofic_tex.admin_audit_entries (target_type, target_id, timestamp DESC, id DESC);

-- +goose Down
DROP TABLE syntrofic_tex.admin_audit_entries;
ALTER TABLE syntrofic_tex.users
    DROP COLUMN last_active,
    DROP COLUMN last_logged_in,
    DROP COLUMN login_count;
