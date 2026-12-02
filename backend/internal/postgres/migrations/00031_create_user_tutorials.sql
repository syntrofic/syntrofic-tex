-- +goose Up
CREATE TABLE syntrofic_tex.user_tutorials (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    tutorial_key text NOT NULL,
    completed boolean NOT NULL,
    postponed_until timestamptz,
    CHECK (completed = (postponed_until IS NULL)),
    PRIMARY KEY (user_id, tutorial_key)
);

-- +goose Down
DROP TABLE syntrofic_tex.user_tutorials;
