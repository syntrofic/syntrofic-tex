-- +goose Up
CREATE TABLE syntrofic_tex.user_preferences (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    settings jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(settings) = 'object'),
    locale text NOT NULL DEFAULT '',
    learned_words jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(learned_words) = 'array')
);

-- +goose Down
DROP TABLE syntrofic_tex.user_preferences;
