-- +goose Up
CREATE TABLE syntrofic_tex.system_messages (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    content text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- +goose Down
DROP TABLE syntrofic_tex.system_messages;
