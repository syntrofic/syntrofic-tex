-- +goose Up
CREATE TABLE syntrofic_tex.reference_accounts (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    provider text NOT NULL CHECK (provider IN ('zotero','mendeley')),
    credentials bytea NOT NULL,
    PRIMARY KEY (user_id, provider)
);

CREATE TABLE syntrofic_tex.reference_oauth_requests (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    provider text NOT NULL CHECK (provider IN ('zotero','mendeley')),
    browser bytea NOT NULL CHECK (octet_length(browser) = 32),
    state_hash bytea NOT NULL CHECK (octet_length(state_hash) = 32),
    payload bytea NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, provider, browser)
);
CREATE INDEX reference_oauth_requests_expiry ON syntrofic_tex.reference_oauth_requests (expires_at);

ALTER TABLE syntrofic_tex.project_entries ADD COLUMN linked_reference jsonb
    CHECK (linked_reference IS NULL OR (kind = 'file'
        AND jsonb_typeof(linked_reference) = 'object'
        AND linked_reference ?& ARRAY['provider', 'importer_id', 'importedAt']
        AND linked_reference->>'provider' IN ('zotero', 'mendeley')));

-- +goose Down
ALTER TABLE syntrofic_tex.project_entries DROP COLUMN linked_reference;
DROP TABLE syntrofic_tex.reference_oauth_requests;
DROP TABLE syntrofic_tex.reference_accounts;
