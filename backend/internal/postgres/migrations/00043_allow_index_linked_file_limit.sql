-- +goose Up
ALTER TABLE syntrofic_tex.linked_file_limits
    DROP CONSTRAINT linked_file_limits_action_check,
    ADD CONSTRAINT linked_file_limits_action_check CHECK (action IN ('create', 'refresh', 'index'));

-- +goose Down
DELETE FROM syntrofic_tex.linked_file_limits WHERE action = 'index';
ALTER TABLE syntrofic_tex.linked_file_limits
    DROP CONSTRAINT linked_file_limits_action_check,
    ADD CONSTRAINT linked_file_limits_action_check CHECK (action IN ('create', 'refresh'));
