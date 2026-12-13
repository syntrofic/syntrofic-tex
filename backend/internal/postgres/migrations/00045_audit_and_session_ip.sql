-- +goose Up
ALTER TABLE syntrofic_tex.sessions
    ADD COLUMN ip_address text NOT NULL DEFAULT '';
ALTER TABLE syntrofic_tex.users
    ADD COLUMN last_login_ip text NOT NULL DEFAULT '';
ALTER TABLE syntrofic_tex.admin_audit_entries
    ADD COLUMN ip_address text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE syntrofic_tex.admin_audit_entries DROP COLUMN ip_address;
ALTER TABLE syntrofic_tex.users DROP COLUMN last_login_ip;
ALTER TABLE syntrofic_tex.sessions DROP COLUMN ip_address;
