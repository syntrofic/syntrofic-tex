-- +goose Up
CREATE TABLE syntrofic_tex.project_chat_messages (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (id ~ '^[0-9a-f]{24}$'),
    user_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    content text NOT NULL CHECK (content <> ''),
    sent_at bigint NOT NULL CHECK (sent_at >= 0),
    edited_at bigint CHECK (edited_at >= sent_at),
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, sent_at)
);

CREATE TABLE syntrofic_tex.project_chat_send_limits (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    started_at timestamptz NOT NULL,
    messages integer NOT NULL CHECK (messages > 0 AND messages <= 100)
);

-- +goose Down
DROP TABLE syntrofic_tex.project_chat_send_limits;
DROP TABLE syntrofic_tex.project_chat_messages;
