-- +goose Up
CREATE TABLE syntrofic_tex.document_updates (
    project_id text NOT NULL,
    document_id text NOT NULL,
    sequence bigint GENERATED ALWAYS AS IDENTITY,
    payload bytea NOT NULL CHECK (octet_length(payload) > 0),
    PRIMARY KEY (project_id, document_id, sequence),
    FOREIGN KEY (project_id, document_id)
        REFERENCES syntrofic_tex.project_entries(project_id, id)
        ON DELETE CASCADE
);

-- +goose Down
DROP TABLE syntrofic_tex.document_updates;
