-- +goose Up
CREATE TABLE syntrofic_tex.account_feature_overrides (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    compile_timeout integer CHECK (compile_timeout BETWEEN 1 AND 600),
    versioning boolean,
    track_changes boolean
);

ALTER TABLE syntrofic_tex.legacy_account_imports
    ADD COLUMN features_imported boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE syntrofic_tex.legacy_account_imports DROP COLUMN features_imported;
DROP TABLE syntrofic_tex.account_feature_overrides;
