-- +goose Up
CREATE TABLE syntrofic_tex.legacy_project_imports (
    source text NOT NULL CHECK (source <> '' AND octet_length(source) <= 100),
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint) = 32),
    imported_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (source, project_id),
    UNIQUE (project_id)
);

CREATE TABLE syntrofic_tex.legacy_history_authors (
    project_id text NOT NULL,
    version bigint NOT NULL,
    ordinal integer NOT NULL CHECK (ordinal >= 0),
    author_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    PRIMARY KEY (project_id, version, ordinal),
    UNIQUE (project_id, version, author_id),
    FOREIGN KEY (project_id, version) REFERENCES syntrofic_tex.history_revisions(project_id, version) ON DELETE CASCADE
);

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.history_revision_authors(project text, revision bigint, primary_author text) RETURNS jsonb
LANGUAGE SQL STABLE AS $$
    SELECT coalesce(
        (SELECT jsonb_agg(jsonb_build_object('id', u.id, 'email', u.email, 'first_name', u.first_name, 'last_name', u.last_name) ORDER BY a.ordinal)
           FROM syntrofic_tex.legacy_history_authors a JOIN syntrofic_tex.users u ON u.id = a.author_id
          WHERE (a.project_id, a.version) = (project, revision)),
        (SELECT jsonb_build_array(jsonb_build_object('id', id, 'email', email, 'first_name', first_name, 'last_name', last_name))
           FROM syntrofic_tex.users WHERE id = primary_author),
        '[null]'::jsonb);
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION syntrofic_tex.history_revision_authors(text, bigint, text);
DROP TABLE syntrofic_tex.legacy_history_authors;
DROP TABLE syntrofic_tex.legacy_project_imports;
