-- +goose Up
CREATE TABLE syntrofic_tex.user_ai_access (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    enabled boolean NOT NULL
);

CREATE TABLE syntrofic_tex.user_ai_usage (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    period text NOT NULL CHECK (period IN ('month','week')),
    starts_on date NOT NULL,
    tokens bigint NOT NULL CHECK (tokens >= 0),
    PRIMARY KEY (user_id, period, starts_on)
);

-- +goose Down
DROP TABLE syntrofic_tex.user_ai_usage;
DROP TABLE syntrofic_tex.user_ai_access;
