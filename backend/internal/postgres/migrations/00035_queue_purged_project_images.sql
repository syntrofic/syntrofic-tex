-- +goose Up
CREATE INDEX project_tombstones_expiration ON syntrofic_tex.projects(deleted_at, id) WHERE deleted_at IS NOT NULL;
CREATE INDEX project_attachment_images ON syntrofic_tex.project_attachments(image_object_id) WHERE image_object_id IS NOT NULL;
CREATE INDEX project_history_images ON syntrofic_tex.history_entries(image_object_id) WHERE image_object_id IS NOT NULL;

CREATE TABLE syntrofic_tex.project_image_retirements (
    object_id text PRIMARY KEY CHECK (object_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'),
    next_attempt_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX project_image_retirements_due ON syntrofic_tex.project_image_retirements(next_attempt_at, object_id);

-- +goose Down
DROP TABLE syntrofic_tex.project_image_retirements;
DROP INDEX syntrofic_tex.project_history_images;
DROP INDEX syntrofic_tex.project_attachment_images;
DROP INDEX syntrofic_tex.project_tombstones_expiration;
