-- +goose Up
CREATE TABLE syntrofic_tex.realtime_tickets (
    session_id text PRIMARY KEY,
    project_id text NOT NULL,
    user_id text NOT NULL,
    expires_at timestamptz NOT NULL
);

CREATE INDEX realtime_tickets_expires ON syntrofic_tex.realtime_tickets (expires_at);

-- +goose Down
DROP TABLE syntrofic_tex.realtime_tickets;
