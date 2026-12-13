-- +goose Up
CREATE TABLE syntrofic_tex.template_image_refs (
    template_id text NOT NULL REFERENCES syntrofic_tex.templates(id) ON DELETE CASCADE,
    image_object_id text NOT NULL CHECK (image_object_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'),
    PRIMARY KEY (template_id, image_object_id)
);
CREATE INDEX template_image_refs_object ON syntrofic_tex.template_image_refs(image_object_id);

-- +goose Down
DROP TABLE syntrofic_tex.template_image_refs;
