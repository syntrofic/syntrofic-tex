-- +goose Up
CREATE TABLE syntrofic_tex.site_editor_state (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    editor_open boolean NOT NULL DEFAULT true,
    disconnect_generation bigint NOT NULL DEFAULT 0 CHECK (disconnect_generation >= 0)
);
INSERT INTO syntrofic_tex.site_editor_state DEFAULT VALUES;

CREATE TABLE syntrofic_tex.site_editor_disconnects (
    generation bigint PRIMARY KEY CHECK (generation > 0),
    issued_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    delay_ms bigint NOT NULL CHECK (delay_ms BETWEEN 1 AND 2147483647)
);

-- +goose Down
DROP TABLE syntrofic_tex.site_editor_disconnects;
DROP TABLE syntrofic_tex.site_editor_state;
