-- +goose Up
ALTER TABLE syntrofic_tex.users
    ADD COLUMN IF NOT EXISTS suspended boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE syntrofic_tex.users
    DROP COLUMN IF EXISTS suspended;
