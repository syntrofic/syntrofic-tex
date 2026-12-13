-- +goose Up
ALTER TABLE syntrofic_tex.account_feature_overrides
    ADD COLUMN collaborators integer CHECK (collaborators = -1 OR collaborators >= 1),
    ADD COLUMN symbol_palette boolean,
    ADD COLUMN git_bridge boolean,
    ADD COLUMN dropbox boolean,
    ADD COLUMN github boolean,
    ADD COLUMN gitlab boolean,
    ADD COLUMN gitea boolean,
    ADD COLUMN zotero boolean,
    ADD COLUMN mendeley boolean;

-- +goose Down
ALTER TABLE syntrofic_tex.account_feature_overrides
    DROP COLUMN mendeley,
    DROP COLUMN zotero,
    DROP COLUMN gitea,
    DROP COLUMN gitlab,
    DROP COLUMN github,
    DROP COLUMN dropbox,
    DROP COLUMN git_bridge,
    DROP COLUMN symbol_palette,
    DROP COLUMN collaborators;
