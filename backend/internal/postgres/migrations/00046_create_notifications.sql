-- +goose Up
CREATE TABLE syntrofic_tex.notifications (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    key text NOT NULL,
    template_key text NOT NULL,
    message_opts jsonb NOT NULL DEFAULT '{}'::jsonb,
    hide_html boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (user_id, key)
);

CREATE INDEX notifications_user_created ON syntrofic_tex.notifications (user_id, created_at DESC);

CREATE TABLE syntrofic_tex.project_notification_preferences (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    preferences jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, project_id)
);

-- +goose Down
DROP TABLE syntrofic_tex.project_notification_preferences;
DROP TABLE syntrofic_tex.notifications;
