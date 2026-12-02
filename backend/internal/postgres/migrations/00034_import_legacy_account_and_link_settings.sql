-- +goose Up
CREATE TABLE syntrofic_tex.legacy_account_imports (
    source text NOT NULL CHECK (source <> '' AND octet_length(source) <= 100),
    source_user_id text NOT NULL CHECK (source_user_id ~ '^[0-9a-f]{24}$'),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    PRIMARY KEY (source, source_user_id),
    UNIQUE (source, user_id)
);

ALTER TABLE syntrofic_tex.project_sharing_links ADD COLUMN imported_token_digest bytea
    CHECK (imported_token_digest IS NULL OR (octet_length(imported_token_digest) = 32 AND role IS NOT NULL));

-- +goose Down
ALTER TABLE syntrofic_tex.project_sharing_links DROP COLUMN imported_token_digest;
DROP TABLE syntrofic_tex.legacy_account_imports;
