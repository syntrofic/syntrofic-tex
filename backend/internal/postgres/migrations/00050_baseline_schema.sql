-- +goose Up
-- Baseline schema for Syntrofic TeX (v50, squashed from 00001..00050).
-- Incremental migrations 00051+ apply cleanly on both fresh DBs and existing v50 DBs.
CREATE SCHEMA syntrofic_tex;

-- ============================================================================
-- 1. Authentication, Sessions, Preferences & Administration
-- ============================================================================
CREATE TABLE syntrofic_tex.users (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    issuer text NOT NULL,
    subject text NOT NULL,
    email text NOT NULL DEFAULT '',
    email_verified boolean NOT NULL DEFAULT false,
    first_name text NOT NULL DEFAULT '',
    last_name text NOT NULL DEFAULT '',
    display_name text NOT NULL DEFAULT '',
    username text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    login_count bigint NOT NULL DEFAULT 0 CHECK (login_count >= 0),
    last_logged_in timestamptz,
    last_active timestamptz,
    last_login_ip text NOT NULL DEFAULT '',
    suspended boolean NOT NULL DEFAULT false,
    UNIQUE (issuer, subject)
);
CREATE INDEX project_guest_principal_cleanup ON syntrofic_tex.users (created_at, id)
    WHERE issuer = 'syntrofic:project-guest';

CREATE TABLE syntrofic_tex.login_flows (
    state_hash bytea PRIMARY KEY CHECK (octet_length(state_hash) = 32),
    browser_hash bytea NOT NULL CHECK (octet_length(browser_hash) = 32),
    nonce text NOT NULL,
    verifier text NOT NULL,
    return_path text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX login_flows_expiration ON syntrofic_tex.login_flows (expires_at);

CREATE TABLE syntrofic_tex.sessions (
    token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at timestamptz NOT NULL,
    ip_address text NOT NULL DEFAULT ''
);
CREATE INDEX sessions_expiration ON syntrofic_tex.sessions (expires_at);
CREATE INDEX sessions_user_id ON syntrofic_tex.sessions (user_id);

CREATE TABLE syntrofic_tex.user_preferences (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    settings jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(settings) = 'object'),
    locale text NOT NULL DEFAULT '',
    learned_words jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(learned_words) = 'array')
);

CREATE TABLE syntrofic_tex.user_tutorials (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    tutorial_key text NOT NULL,
    completed boolean NOT NULL,
    postponed_until timestamptz,
    CHECK (completed = (postponed_until IS NULL)),
    PRIMARY KEY (user_id, tutorial_key)
);

CREATE TABLE syntrofic_tex.account_feature_overrides (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    compile_timeout integer CHECK (compile_timeout BETWEEN 1 AND 600),
    versioning boolean,
    track_changes boolean,
    collaborators integer CHECK (collaborators = -1 OR collaborators >= 1),
    symbol_palette boolean,
    git_bridge boolean,
    dropbox boolean,
    github boolean,
    gitlab boolean,
    gitea boolean,
    zotero boolean,
    mendeley boolean
);

CREATE TABLE syntrofic_tex.legacy_account_imports (
    source text NOT NULL CHECK (source <> '' AND octet_length(source) <= 100),
    source_user_id text NOT NULL CHECK (source_user_id ~ '^[0-9a-f]{24}$'),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    features_imported boolean NOT NULL DEFAULT false,
    PRIMARY KEY (source, source_user_id),
    UNIQUE (source, user_id)
);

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

CREATE TABLE syntrofic_tex.system_messages (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    content text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE syntrofic_tex.admin_audit_entries (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    target_type text NOT NULL CHECK (target_type IN ('user', 'project', 'template')),
    target_id text NOT NULL CHECK (target_id ~ '^[0-9a-f]{24}$'),
    operation text NOT NULL,
    initiator_id text NOT NULL,
    initiator_email text NOT NULL,
    timestamp timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    info jsonb,
    ip_address text NOT NULL DEFAULT ''
);
CREATE INDEX admin_audit_target ON syntrofic_tex.admin_audit_entries (target_type, target_id, timestamp DESC, id DESC);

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

-- ============================================================================
-- 2. Projects, Entries, Attachments & Collaboration
-- ============================================================================
CREATE TABLE syntrofic_tex.projects (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    owner_id text NOT NULL REFERENCES syntrofic_tex.users(id),
    name text NOT NULL CHECK (name <> ''),
    compiler text NOT NULL DEFAULT 'pdflatex' CHECK (compiler IN ('pdflatex', 'latex', 'xelatex', 'lualatex')),
    image_name text NOT NULL DEFAULT '',
    spell_check_language text NOT NULL DEFAULT 'en_US',
    reference_format text NOT NULL DEFAULT 'bibtex' CHECK (reference_format IN ('bibtex', 'biblatex')),
    png2pdf boolean NOT NULL DEFAULT false,
    root_doc_id text,
    main_bibliography_doc_id text,
    last_updated_by text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    last_updated timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    deleted_at timestamptz,
    deleted_by text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL
);
CREATE INDEX projects_owner_id ON syntrofic_tex.projects (owner_id);
CREATE INDEX project_tombstones_expiration ON syntrofic_tex.projects(deleted_at, id) WHERE deleted_at IS NOT NULL;

CREATE TABLE syntrofic_tex.project_members (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    role text NOT NULL CHECK (role IN ('owner', 'readAndWrite', 'readOnly', 'review')),
    archived boolean NOT NULL DEFAULT false,
    trashed boolean NOT NULL DEFAULT false,
    PRIMARY KEY (project_id, user_id)
);
CREATE INDEX project_members_user_id ON syntrofic_tex.project_members (user_id, project_id);
CREATE UNIQUE INDEX project_owner_membership ON syntrofic_tex.project_members (project_id) WHERE role = 'owner';

CREATE TABLE syntrofic_tex.project_entries (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (id ~ '^[0-9a-f]{24}$'),
    parent_id text,
    kind text NOT NULL CHECK (kind IN ('folder', 'doc', 'file')),
    name text NOT NULL CHECK (name <> '' AND name NOT IN ('.', '..') AND octet_length(name) <= 255
        AND NOT (name ~ '[[:cntrl:]]') AND strpos(name, '/') = 0 AND strpos(name, chr(92)) = 0),
    body text,
    asset text,
    version bigint NOT NULL DEFAULT 0 CHECK (version >= 0),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    linked_reference jsonb,
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id, parent_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE CASCADE,
    UNIQUE (project_id, parent_id, name),
    CHECK (parent_id IS NOT NULL OR kind = 'folder'),
    CHECK (parent_id IS DISTINCT FROM id),
    CHECK ((kind = 'doc') = (body IS NOT NULL)),
    CHECK ((kind = 'file') = (asset IS NOT NULL)),
    CONSTRAINT project_entries_linked_reference_check CHECK (linked_reference IS NULL OR (kind='file'
        AND jsonb_typeof(linked_reference)='object'
        AND linked_reference ?& ARRAY['provider','importedAt']
        AND CASE linked_reference->>'provider'
            WHEN 'zotero' THEN linked_reference ? 'importer_id'
            WHEN 'mendeley' THEN linked_reference ? 'importer_id'
            WHEN 'url' THEN linked_reference ? 'url'
            WHEN 'project_file' THEN linked_reference ?& ARRAY['source_project_id','source_entity_path']
            WHEN 'project_output_file' THEN linked_reference ?& ARRAY['source_project_id','source_output_file_path']
            ELSE false
        END))
);
CREATE UNIQUE INDEX project_root_folder ON syntrofic_tex.project_entries (project_id) WHERE parent_id IS NULL;

ALTER TABLE syntrofic_tex.projects
    ADD FOREIGN KEY (id, root_doc_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE SET NULL (root_doc_id),
    ADD FOREIGN KEY (id, main_bibliography_doc_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE SET NULL (main_bibliography_doc_id);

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

CREATE TABLE syntrofic_tex.project_attachments (
    project_id text NOT NULL,
    entry_id text NOT NULL,
    git_hash text NOT NULL CHECK (git_hash ~ '^[0-9a-f]{40}$'),
    content_type text NOT NULL,
    content bytea,
    image_object_id text,
    byte_size bigint CHECK (byte_size IS NULL OR (byte_size >= 0 AND byte_size <= 52428800)),
    content_sha256 text CHECK (content_sha256 IS NULL OR content_sha256 ~ '^[0-9a-f]{64}$'),
    PRIMARY KEY (project_id, entry_id),
    FOREIGN KEY (project_id, entry_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE CASCADE,
    CHECK ((content IS NOT NULL) <> (image_object_id IS NOT NULL)),
    CHECK (content IS NULL OR octet_length(content) <= 52428800),
    CHECK (image_object_id IS NULL OR image_object_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$')
);
CREATE INDEX project_attachment_images ON syntrofic_tex.project_attachments(image_object_id) WHERE image_object_id IS NOT NULL;

CREATE TABLE syntrofic_tex.project_tags (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    name text NOT NULL CHECK (name <> ''),
    color text,
    UNIQUE (user_id, id),
    UNIQUE (user_id, name)
);

CREATE TABLE syntrofic_tex.project_tag_members (
    user_id text NOT NULL,
    tag_id text NOT NULL,
    project_id text NOT NULL,
    PRIMARY KEY (tag_id, project_id),
    FOREIGN KEY (user_id, tag_id) REFERENCES syntrofic_tex.project_tags(user_id, id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, user_id) REFERENCES syntrofic_tex.project_members(project_id, user_id) ON DELETE CASCADE
);
CREATE INDEX project_tag_members_by_project ON syntrofic_tex.project_tag_members (project_id, user_id);

CREATE TABLE syntrofic_tex.project_notification_preferences (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    preferences jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, project_id)
);

-- ============================================================================
-- 3. Sharing, Guests, Invites & Legacy Links
-- ============================================================================
CREATE TABLE syntrofic_tex.project_invites (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    email text NOT NULL CHECK (email <> ''),
    role text NOT NULL CHECK (role IN ('readOnly', 'review', 'readAndWrite')),
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    expires_at timestamptz NOT NULL,
    UNIQUE (project_id, email)
);

CREATE TABLE syntrofic_tex.project_sharing_links (
    project_id text PRIMARY KEY REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    id text NOT NULL UNIQUE CHECK (id ~ '^[0-9a-f]{24}$'),
    role text CHECK (role IN ('readOnly', 'review', 'readAndWrite')),
    imported_token_digest bytea CHECK (imported_token_digest IS NULL OR (octet_length(imported_token_digest) = 32 AND role IS NOT NULL))
);

CREATE TABLE syntrofic_tex.project_access_requests (
    project_id text NOT NULL,
    user_id text NOT NULL,
    role text NOT NULL CHECK (role IN ('review', 'readAndWrite')),
    requested_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (project_id, user_id),
    FOREIGN KEY (project_id, user_id) REFERENCES syntrofic_tex.project_members(project_id, user_id) ON DELETE CASCADE
);

CREATE TABLE syntrofic_tex.project_mail_limits (
    kind text NOT NULL,
    project_id text REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    started_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    used integer NOT NULL DEFAULT 1 CHECK (used > 0),
    UNIQUE NULLS NOT DISTINCT (kind, project_id, user_id),
    CHECK ((kind = 'invite' AND (project_id IS NULL) <> (user_id IS NULL))
        OR (kind = 'access-request' AND project_id IS NOT NULL AND user_id IS NOT NULL))
);

CREATE TABLE syntrofic_tex.project_legacy_links (
    project_id text PRIMARY KEY REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    read_digest bytea NOT NULL UNIQUE CHECK (octet_length(read_digest) = 32),
    edit_digest bytea NOT NULL UNIQUE CHECK (octet_length(edit_digest) = 32),
    sealed_tokens bytea NOT NULL,
    enabled boolean NOT NULL DEFAULT true
);

CREATE TABLE syntrofic_tex.project_legacy_members (
    project_id text NOT NULL REFERENCES syntrofic_tex.project_legacy_links(project_id) ON DELETE CASCADE,
    user_id text NOT NULL,
    PRIMARY KEY (project_id, user_id),
    FOREIGN KEY (project_id, user_id) REFERENCES syntrofic_tex.project_members(project_id, user_id) ON DELETE CASCADE
);

CREATE TABLE syntrofic_tex.project_guest_grants (
    project_id text NOT NULL,
    user_id text NOT NULL,
    cookie_hash bytea NOT NULL UNIQUE CHECK (octet_length(cookie_hash) = 32),
    link_kind text NOT NULL CHECK (link_kind IN ('modern', 'legacy-read', 'legacy-edit')),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, user_id),
    FOREIGN KEY (project_id, user_id) REFERENCES syntrofic_tex.project_members(project_id, user_id) ON DELETE CASCADE
);
CREATE INDEX project_guest_grants_expiration ON syntrofic_tex.project_guest_grants (expires_at);

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.project_membership_active(project text, subject text) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM syntrofic_tex.projects p
        JOIN syntrofic_tex.project_members m ON m.project_id = p.id AND m.user_id = subject
        JOIN syntrofic_tex.users u ON u.id = m.user_id
         WHERE p.id = project AND p.deleted_at IS NULL AND NOT u.suspended
    ) AND NOT EXISTS (
        SELECT 1 FROM syntrofic_tex.project_guest_grants g
         WHERE g.project_id = project AND g.user_id = subject AND g.expires_at <= CURRENT_TIMESTAMP
    )
$$;
-- +goose StatementEnd

-- ============================================================================
-- 4. Review Comments, Tracked Changes & Chat
-- ============================================================================
CREATE TABLE syntrofic_tex.review_threads (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (id ~ '^[0-9a-f]{24}$'),
    document_id text NOT NULL CHECK (document_id ~ '^[0-9a-f]{24}$'),
    anchor_start text NOT NULL CHECK (octet_length(anchor_start) BETWEEN 1 AND 128),
    anchor_end text NOT NULL CHECK (octet_length(anchor_end) BETWEEN 1 AND 128),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    creator_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    resolved_at timestamptz,
    resolver_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    PRIMARY KEY (project_id, id)
);
CREATE INDEX review_threads_by_document ON syntrofic_tex.review_threads(project_id, document_id);

CREATE TABLE syntrofic_tex.review_messages (
    project_id text NOT NULL,
    thread_id text NOT NULL,
    id text NOT NULL CHECK (id ~ '^[0-9a-f]{24}$'),
    author_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    content text NOT NULL CHECK (octet_length(content) BETWEEN 1 AND 32768),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    edited_at timestamptz,
    PRIMARY KEY (project_id, thread_id, id),
    FOREIGN KEY (project_id, thread_id) REFERENCES syntrofic_tex.review_threads(project_id, id) ON DELETE CASCADE
);

CREATE TABLE syntrofic_tex.review_tracking_settings (
    project_id text PRIMARY KEY REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    enabled jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(enabled) = 'object')
);

CREATE TABLE syntrofic_tex.review_changes (
    project_id text NOT NULL,
    document_id text NOT NULL,
    id text NOT NULL CHECK (id ~ '^[0-9a-f]{24}$'),
    ordinal integer NOT NULL CHECK (ordinal >= 0),
    author_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL,
    anchor_start text NOT NULL CHECK (octet_length(anchor_start) BETWEEN 1 AND 128),
    anchor_end text NOT NULL CHECK (octet_length(anchor_end) BETWEEN 1 AND 128),
    deleted_text text CHECK (deleted_text <> ''),
    PRIMARY KEY (project_id, document_id, id),
    FOREIGN KEY (project_id, document_id) REFERENCES syntrofic_tex.project_entries(project_id, id) ON DELETE CASCADE
);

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

-- ============================================================================
-- 5. History Snapshots & Review History
-- ============================================================================
CREATE TABLE syntrofic_tex.history_revisions (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    version bigint NOT NULL CHECK (version >= 0),
    name text NOT NULL,
    root_doc_id text,
    main_bibliography_doc_id text,
    author_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    changed_at timestamptz NOT NULL,
    origin jsonb,
    PRIMARY KEY (project_id, version)
);

CREATE TABLE syntrofic_tex.history_entries (
    project_id text NOT NULL,
    entry_id text NOT NULL,
    since_version bigint NOT NULL,
    until_version bigint,
    parent_id text,
    kind text NOT NULL,
    name text NOT NULL,
    body text,
    asset text,
    doc_version bigint NOT NULL,
    created_at timestamptz NOT NULL,
    git_hash text,
    content_type text,
    content bytea,
    image_object_id text,
    linked_reference jsonb,
    byte_size bigint CHECK (byte_size IS NULL OR (byte_size >= 0 AND byte_size <= 52428800)),
    content_sha256 text CHECK (content_sha256 IS NULL OR content_sha256 ~ '^[0-9a-f]{64}$'),
    PRIMARY KEY (project_id, entry_id, since_version),
    FOREIGN KEY (project_id, since_version)
        REFERENCES syntrofic_tex.history_revisions(project_id, version) ON DELETE CASCADE,
    CHECK (until_version IS NULL OR since_version < until_version)
);
CREATE UNIQUE INDEX current_history_entry ON syntrofic_tex.history_entries (project_id, entry_id)
    WHERE until_version IS NULL;
CREATE INDEX history_entries_by_revision ON syntrofic_tex.history_entries (project_id, since_version);
CREATE INDEX history_entries_by_ending ON syntrofic_tex.history_entries (project_id, until_version)
    WHERE until_version IS NOT NULL;
CREATE INDEX history_entries_by_hash ON syntrofic_tex.history_entries (project_id, git_hash)
    WHERE git_hash IS NOT NULL;
CREATE INDEX project_history_images ON syntrofic_tex.history_entries(image_object_id) WHERE image_object_id IS NOT NULL;

CREATE TABLE syntrofic_tex.history_labels (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    project_id text NOT NULL,
    version bigint NOT NULL,
    user_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    comment text NOT NULL CHECK (comment <> '' AND octet_length(comment) <= 512),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (project_id, version)
        REFERENCES syntrofic_tex.history_revisions(project_id, version) ON DELETE CASCADE
);
CREATE INDEX history_labels_by_version ON syntrofic_tex.history_labels (project_id, version);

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

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.capture_project_history(target_project text) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    current_project syntrofic_tex.projects%ROWTYPE;
BEGIN
    SELECT * INTO current_project FROM syntrofic_tex.projects WHERE id = target_project;
    IF NOT FOUND OR EXISTS (
        SELECT 1 FROM syntrofic_tex.history_revisions
         WHERE project_id = target_project AND version = current_project.revision
    ) THEN
        RETURN;
    END IF;

    IF current_project.revision = 1 THEN
        INSERT INTO syntrofic_tex.history_revisions (project_id, version, name, changed_at)
        VALUES (target_project, 0, current_project.name, current_project.last_updated)
        ON CONFLICT DO NOTHING;
    END IF;
    INSERT INTO syntrofic_tex.history_revisions
        (project_id, version, name, root_doc_id, main_bibliography_doc_id, author_id, changed_at, origin)
    VALUES (target_project, current_project.revision, current_project.name, current_project.root_doc_id,
            current_project.main_bibliography_doc_id, current_project.last_updated_by, current_project.last_updated,
            NULLIF(current_setting('syntrofic_tex.history_origin', true), '')::jsonb);

    UPDATE syntrofic_tex.history_entries h
       SET until_version = current_project.revision
     WHERE h.project_id = target_project AND h.until_version IS NULL
       AND NOT EXISTS (
           SELECT 1
             FROM syntrofic_tex.project_entries e
             LEFT JOIN syntrofic_tex.project_attachments a ON (a.project_id, a.entry_id) = (e.project_id, e.id)
            WHERE (e.project_id, e.id) = (h.project_id, h.entry_id)
              AND (e.parent_id, e.kind, e.name, e.version, e.asset, a.git_hash, a.image_object_id)
                  IS NOT DISTINCT FROM
                  (h.parent_id, h.kind, h.name, h.doc_version, h.asset, h.git_hash, h.image_object_id)
       );

    INSERT INTO syntrofic_tex.history_entries
        (project_id, entry_id, since_version, parent_id, kind, name, body, asset, doc_version, created_at,
         git_hash, content_type, content, image_object_id, byte_size, content_sha256)
    SELECT e.project_id, e.id, current_project.revision, e.parent_id, e.kind, e.name, e.body, e.asset,
           e.version, e.created_at, a.git_hash, a.content_type, a.content, a.image_object_id, a.byte_size, a.content_sha256
      FROM syntrofic_tex.project_entries e
      LEFT JOIN syntrofic_tex.project_attachments a ON (a.project_id, a.entry_id) = (e.project_id, e.id)
     WHERE e.project_id = target_project
       AND NOT EXISTS (
           SELECT 1 FROM syntrofic_tex.history_entries h
            WHERE (h.project_id, h.entry_id) = (e.project_id, e.id) AND h.until_version IS NULL
       );
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.record_project_history() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM syntrofic_tex.capture_project_history(NEW.id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER record_project_history
AFTER INSERT OR UPDATE OF revision ON syntrofic_tex.projects
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION syntrofic_tex.record_project_history();

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.capture_linked_reference_history() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE syntrofic_tex.history_entries history
       SET linked_reference = entry.linked_reference
      FROM inserted_history inserted
      JOIN syntrofic_tex.project_entries entry
        ON (entry.project_id, entry.id) = (inserted.project_id, inserted.entry_id)
     WHERE (history.project_id, history.entry_id, history.since_version) =
           (inserted.project_id, inserted.entry_id, inserted.since_version)
       AND inserted.linked_reference IS NULL AND entry.linked_reference IS NOT NULL;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER preserve_linked_reference_history
AFTER INSERT ON syntrofic_tex.history_entries
REFERENCING NEW TABLE AS inserted_history
FOR EACH STATEMENT EXECUTE FUNCTION syntrofic_tex.capture_linked_reference_history();

CREATE TABLE syntrofic_tex.history_review_documents (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    document_id text NOT NULL,
    document_version bigint NOT NULL,
    updates bytea[] NOT NULL CHECK (cardinality(updates) > 0),
    PRIMARY KEY (project_id, document_id, document_version)
);

CREATE TABLE syntrofic_tex.history_review_ranges (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    document_id text NOT NULL,
    since_version bigint NOT NULL,
    until_version bigint,
    document_version bigint,
    comments jsonb NOT NULL CHECK (jsonb_typeof(comments) = 'array'),
    changes jsonb NOT NULL CHECK (jsonb_typeof(changes) = 'array'),
    PRIMARY KEY (project_id, document_id, since_version),
    FOREIGN KEY (project_id, document_id, document_version)
        REFERENCES syntrofic_tex.history_review_documents(project_id, document_id, document_version) ON DELETE CASCADE
        DEFERRABLE INITIALLY DEFERRED,
    CHECK (until_version IS NULL OR since_version < until_version),
    CHECK ((document_version IS NULL) = (comments = '[]'::jsonb AND changes = '[]'::jsonb))
);
CREATE UNIQUE INDEX current_history_review_range ON syntrofic_tex.history_review_ranges (project_id, document_id)
    WHERE until_version IS NULL;

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.capture_review_history(target_project text) RETURNS void
LANGUAGE sql AS $$
    WITH previous AS MATERIALIZED (
        SELECT document_id, document_version, comments, changes
          FROM syntrofic_tex.history_review_ranges WHERE project_id = target_project AND until_version IS NULL
    ), ids AS (
        SELECT document_id FROM syntrofic_tex.review_threads WHERE project_id = target_project
        UNION
        SELECT document_id FROM syntrofic_tex.review_changes WHERE project_id = target_project
        UNION
        SELECT document_id FROM previous WHERE document_version IS NOT NULL
    ), snapshot AS (
        SELECT e.id AS document_id, e.version AS document_version,
               coalesce(c.items, '[]'::jsonb) AS comments, coalesce(t.items, '[]'::jsonb) AS changes
          FROM ids
          JOIN syntrofic_tex.project_entries e ON e.project_id = target_project AND e.id = ids.document_id
          LEFT JOIN LATERAL (
              SELECT jsonb_agg(jsonb_build_object(
                  'id', a.id, 'anchor', jsonb_build_object('start', a.anchor_start, 'end', a.anchor_end),
                  'created', a.created_at, 'author', coalesce(a.creator_id, ''),
                  'resolved', a.resolved_at IS NOT NULL) ORDER BY a.created_at, a.id) AS items
                FROM syntrofic_tex.review_threads a
               WHERE (a.project_id, a.document_id) = (e.project_id, e.id)
          ) c ON true
          LEFT JOIN LATERAL (
              SELECT jsonb_agg(jsonb_build_object(
                  'id', a.id, 'anchor', jsonb_build_object('start', a.anchor_start, 'end', a.anchor_end),
                  'deleted', a.deleted_text, 'metadata', jsonb_build_object(
                      'user_id', coalesce(a.author_id, ''), 'ts', a.created_at)) ORDER BY a.ordinal) AS items
                FROM syntrofic_tex.review_changes a
               WHERE (a.project_id, a.document_id) = (e.project_id, e.id)
          ) t ON true
    ), pending AS MATERIALIZED (
        SELECT s.document_id,
               CASE WHEN s.comments <> '[]'::jsonb OR s.changes <> '[]'::jsonb THEN s.document_version END AS document_version,
               s.comments, s.changes
          FROM snapshot s
    ), changed AS MATERIALIZED (
        SELECT p.* FROM pending p
          LEFT JOIN previous b USING (document_id)
         WHERE (p.document_version, p.comments, p.changes) IS DISTINCT FROM
               (b.document_version, coalesce(b.comments, '[]'::jsonb), coalesce(b.changes, '[]'::jsonb))
    ), closed AS (
        UPDATE syntrofic_tex.history_review_ranges h
           SET until_version = p.revision
          FROM syntrofic_tex.projects p
         WHERE p.id = target_project AND h.project_id = p.id AND h.until_version IS NULL
           AND h.since_version < p.revision AND (
               EXISTS (SELECT 1 FROM changed c WHERE c.document_id = h.document_id)
               OR NOT EXISTS (
                   SELECT 1 FROM syntrofic_tex.project_entries e
                    WHERE (e.project_id, e.id) = (h.project_id, h.document_id)
               )
           )
        RETURNING document_id
    ), added AS (
        INSERT INTO syntrofic_tex.history_review_documents (project_id, document_id, document_version, updates)
        SELECT target_project, c.document_id, c.document_version, array_agg(u.payload ORDER BY u.sequence)
          FROM changed c
          JOIN syntrofic_tex.document_updates u ON (u.project_id, u.document_id) = (target_project, c.document_id)
         WHERE c.document_version IS NOT NULL
           AND NOT EXISTS (
               SELECT 1 FROM syntrofic_tex.history_review_documents h
                WHERE (h.project_id, h.document_id, h.document_version) = (target_project, c.document_id, c.document_version)
           )
         GROUP BY c.document_id, c.document_version
        ON CONFLICT DO NOTHING
        RETURNING document_id
    )
    INSERT INTO syntrofic_tex.history_review_ranges (project_id, document_id, since_version, document_version, comments, changes)
    SELECT target_project, c.document_id, p.revision, c.document_version, c.comments, c.changes
      FROM changed c JOIN syntrofic_tex.projects p ON p.id = target_project
      LEFT JOIN closed ON closed.document_id = c.document_id
      LEFT JOIN added ON added.document_id = c.document_id
    ON CONFLICT DO NOTHING;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION syntrofic_tex.record_review_history() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM syntrofic_tex.capture_review_history(NEW.id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER record_review_history
AFTER INSERT OR UPDATE OF revision ON syntrofic_tex.projects
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION syntrofic_tex.record_review_history();

-- ============================================================================
-- 6. Compilations, Conversions, Python Runner & Templates
-- ============================================================================
CREATE TABLE syntrofic_tex.compile_builds (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision > 0),
    input bytea NOT NULL,
    status text NOT NULL CHECK (status IN ('queued', 'running', 'success', 'failure',
        'stopped-on-first-error', 'timedout', 'terminated', 'error')),
    river_job_id bigint UNIQUE,
    attempt integer NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    started_at timestamptz,
    finished_at timestamptz,
    cache_key text,
    auxiliary_key text
);
CREATE UNIQUE INDEX active_compile_build ON syntrofic_tex.compile_builds (project_id, user_id)
    WHERE status IN ('queued', 'running');
CREATE INDEX compile_builds_project ON syntrofic_tex.compile_builds (project_id, created_at DESC);
CREATE INDEX compile_builds_preview_cache ON syntrofic_tex.compile_builds
    (project_id, user_id, cache_key, finished_at DESC)
    WHERE status = 'success' AND cache_key IS NOT NULL;

CREATE TABLE syntrofic_tex.compile_artifacts (
    build_id text NOT NULL REFERENCES syntrofic_tex.compile_builds(id) ON DELETE CASCADE,
    name text NOT NULL,
    content bytea NOT NULL,
    sha256 text NOT NULL,
    PRIMARY KEY (build_id, name)
);

CREATE TABLE syntrofic_tex.compile_auxiliaries (
    project_id text NOT NULL,
    user_id text NOT NULL,
    source_key text NOT NULL CHECK (source_key ~ '^[0-9a-f]{64}$'),
    files jsonb NOT NULL,
    PRIMARY KEY (project_id, user_id),
    FOREIGN KEY (project_id, user_id)
        REFERENCES syntrofic_tex.project_members (project_id, user_id) ON DELETE CASCADE
);

CREATE TABLE syntrofic_tex.document_conversions (
    id uuid PRIMARY KEY,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    project_id text REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    format text NOT NULL CHECK (format IN ('docx', 'html', 'markdown')),
    download_name text NOT NULL,
    input bytea,
    artifact bytea,
    failure text NOT NULL DEFAULT '',
    expires_at timestamptz NOT NULL,
    CHECK (project_id IS NOT NULL OR format IN ('docx', 'markdown')),
    CHECK (num_nonnulls(input, artifact, nullif(failure, '')) = 1)
);
CREATE INDEX document_conversions_expiry ON syntrofic_tex.document_conversions(expires_at);

CREATE TABLE syntrofic_tex.document_conversion_limits (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    scope text NOT NULL,
    window_start timestamptz NOT NULL,
    hits integer NOT NULL CHECK (hits > 0),
    PRIMARY KEY (user_id, scope)
);

CREATE TABLE syntrofic_tex.python_runs (
    id uuid PRIMARY KEY,
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    document_id text NOT NULL CHECK (document_id ~ '^[a-f0-9]{24}$'),
    status text NOT NULL CHECK (status IN ('queued','running','success','failure','error','terminated','timedout')),
    job_id bigint,
    input bytea,
    result jsonb,
    expires_at timestamptz NOT NULL
);
CREATE INDEX python_runs_expiry ON syntrofic_tex.python_runs (expires_at);
CREATE INDEX python_runs_active_user ON syntrofic_tex.python_runs (user_id) WHERE status IN ('queued','running');

CREATE TABLE syntrofic_tex.python_run_output (
    run_id uuid NOT NULL REFERENCES syntrofic_tex.python_runs(id) ON DELETE CASCADE,
    sequence bigint GENERATED ALWAYS AS IDENTITY,
    stream text NOT NULL CHECK (stream IN ('stdout','stderr','info')),
    content text NOT NULL,
    PRIMARY KEY (run_id, sequence)
);

CREATE TABLE syntrofic_tex.python_run_files (
    run_id uuid NOT NULL REFERENCES syntrofic_tex.python_runs(id) ON DELETE CASCADE,
    number integer NOT NULL CHECK (number >= 0),
    path text NOT NULL CHECK (path <> ''),
    content bytea NOT NULL,
    PRIMARY KEY (run_id, number),
    UNIQUE (run_id, path)
);

CREATE TABLE syntrofic_tex.templates (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    owner_id text REFERENCES syntrofic_tex.users(id) ON DELETE SET NULL,
    source_project_id text REFERENCES syntrofic_tex.projects(id) ON DELETE SET NULL,
    name text NOT NULL UNIQUE CHECK (name <> ''),
    category text NOT NULL,
    language text NOT NULL,
    license text NOT NULL,
    author_markdown text NOT NULL,
    description_markdown text NOT NULL,
    version bigint NOT NULL DEFAULT 1 CHECK (version > 0),
    compiler text NOT NULL,
    image_name text NOT NULL,
    main_file text NOT NULL CHECK (main_file <> ''),
    source_snapshot bytea NOT NULL,
    pdf bytea NOT NULL,
    preview_object_id text NOT NULL CHECK (preview_object_id ~ '^[0-9a-f-]{36}$'),
    thumbnail_object_id text NOT NULL CHECK (thumbnail_object_id ~ '^[0-9a-f-]{36}$'),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX templates_category_updated ON syntrofic_tex.templates(category, updated_at, id);
CREATE INDEX templates_updated ON syntrofic_tex.templates(updated_at, id);
CREATE INDEX templates_name_sort ON syntrofic_tex.templates(lower(name), id);

CREATE TABLE syntrofic_tex.template_image_refs (
    template_id text NOT NULL REFERENCES syntrofic_tex.templates(id) ON DELETE CASCADE,
    image_object_id text NOT NULL CHECK (image_object_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'),
    PRIMARY KEY (template_id, image_object_id)
);
CREATE INDEX template_image_refs_object ON syntrofic_tex.template_image_refs(image_object_id);

CREATE TABLE syntrofic_tex.project_image_retirements (
    object_id text PRIMARY KEY CHECK (object_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'),
    next_attempt_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX project_image_retirements_due ON syntrofic_tex.project_image_retirements(next_attempt_at, object_id);

-- ============================================================================
-- 7. Git Bridge, References, Remote Git Sync, Dropbox, AI, MCP, OpenIn & Realtime
-- ============================================================================
CREATE TABLE syntrofic_tex.git_project_heads (
    project_id text PRIMARY KEY REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    branch text NOT NULL CHECK (branch IN ('main', 'master')),
    head text NOT NULL CHECK (head ~ '^[0-9a-f]{40}$' AND head <> repeat('0', 40)),
    revision bigint NOT NULL CHECK (revision > 0)
);

CREATE TABLE syntrofic_tex.git_access_tokens (
    id text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{24}$'),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    token_partial text NOT NULL CHECK (token_partial ~ '^olp_[a-zA-Z0-9]{4}$'),
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP + interval '1 year',
    last_used_at timestamptz
);
CREATE INDEX git_access_tokens_user ON syntrofic_tex.git_access_tokens(user_id, created_at DESC, id DESC);

CREATE TABLE syntrofic_tex.reference_accounts (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    provider text NOT NULL CHECK (provider IN ('zotero','mendeley')),
    credentials bytea NOT NULL,
    PRIMARY KEY (user_id, provider)
);

CREATE TABLE syntrofic_tex.reference_oauth_requests (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    provider text NOT NULL CHECK (provider IN ('zotero','mendeley')),
    browser bytea NOT NULL CHECK (octet_length(browser) = 32),
    state_hash bytea NOT NULL CHECK (octet_length(state_hash) = 32),
    payload bytea NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, provider, browser)
);
CREATE INDEX reference_oauth_requests_expiry ON syntrofic_tex.reference_oauth_requests (expires_at);

CREATE TABLE syntrofic_tex.linked_file_limits (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    action text NOT NULL CONSTRAINT linked_file_limits_action_check CHECK (action IN ('create', 'refresh', 'index')),
    started_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    used integer NOT NULL DEFAULT 1 CHECK (used BETWEEN 1 AND 100),
    PRIMARY KEY (project_id, action)
);

CREATE TABLE syntrofic_tex.remote_git_credentials (
    provider text NOT NULL CHECK (provider IN ('github','gitlab','gitea')),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    sealed bytea NOT NULL CHECK (octet_length(sealed) >= 28),
    PRIMARY KEY (provider,user_id)
);

CREATE TABLE syntrofic_tex.remote_git_authorizations (
    state_hash bytea PRIMARY KEY CHECK (octet_length(state_hash) = 32),
    provider text NOT NULL CHECK (provider IN ('github','gitlab','gitea')),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    session_hash bytea NOT NULL CHECK (octet_length(session_hash) = 32),
    verifier text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX remote_git_authorization_expiry ON syntrofic_tex.remote_git_authorizations(expires_at);

CREATE TABLE syntrofic_tex.remote_git_projects (
    provider text NOT NULL CHECK (provider IN ('github','gitlab','gitea')),
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    repository text NOT NULL CHECK (repository <> ''),
    branch text NOT NULL CHECK (branch <> ''),
    sync_commit text CHECK (sync_commit ~ '^[0-9a-f]{40}$'),
    sync_revision bigint NOT NULL CHECK (sync_revision > 0),
    merge_status text NOT NULL CHECK (merge_status IN ('clean','conflict','diverged')),
    conflict_branch text,
    conflict_commit text CHECK (conflict_commit ~ '^[0-9a-f]{40}$'),
    conflict_revision bigint CHECK (conflict_revision > 0),
    PRIMARY KEY (provider,project_id),
    CHECK ((conflict_branch IS NULL) = (conflict_commit IS NULL)),
    CHECK ((conflict_revision IS NULL) = (conflict_commit IS NULL))
);

CREATE TABLE syntrofic_tex.dropbox_accounts (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    account_id text NOT NULL UNIQUE CHECK (account_id <> ''),
    link_id text NOT NULL CHECK (length(link_id) = 43),
    refresh_token bytea NOT NULL,
    linked_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE syntrofic_tex.dropbox_flows (
    state_hash bytea PRIMARY KEY CHECK (octet_length(state_hash) = 32),
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    session_hash bytea NOT NULL CHECK (octet_length(session_hash) = 32),
    verifier text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX dropbox_flows_expiry ON syntrofic_tex.dropbox_flows(expires_at);

CREATE TABLE syntrofic_tex.dropbox_flash (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    message_key text NOT NULL,
    detail text NOT NULL DEFAULT '',
    success boolean NOT NULL,
    expires_at timestamptz NOT NULL
);

CREATE TABLE syntrofic_tex.dropbox_jobs (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.dropbox_accounts(user_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 1,
    next_run timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    running_until timestamptz,
    running_token text,
    pending boolean NOT NULL DEFAULT true,
    failed boolean NOT NULL DEFAULT false
);
CREATE INDEX dropbox_jobs_ready ON syntrofic_tex.dropbox_jobs(next_run) WHERE pending;

CREATE TABLE syntrofic_tex.dropbox_projects (
    user_id text NOT NULL REFERENCES syntrofic_tex.dropbox_accounts(user_id) ON DELETE CASCADE,
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    folder_id text NOT NULL,
    folder_name text NOT NULL,
    revision bigint NOT NULL DEFAULT 0,
    files jsonb NOT NULL DEFAULT '{}',
    PRIMARY KEY (user_id, project_id),
    UNIQUE (user_id, folder_id)
);

CREATE TABLE syntrofic_tex.dropbox_manual_sync (
    user_id text NOT NULL REFERENCES syntrofic_tex.dropbox_accounts(user_id) ON DELETE CASCADE,
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    next_allowed_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, project_id)
);

CREATE TABLE syntrofic_tex.user_ai_access (
    user_id text PRIMARY KEY REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    enabled boolean NOT NULL
);

CREATE TABLE syntrofic_tex.user_ai_usage (
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    period text NOT NULL CHECK (period IN ('month','week')),
    starts_on date NOT NULL,
    tokens bigint NOT NULL CHECK (tokens >= 0),
    PRIMARY KEY (user_id, period, starts_on)
);

CREATE TABLE syntrofic_tex.project_mcp_limits (
    project_id text NOT NULL REFERENCES syntrofic_tex.projects(id) ON DELETE CASCADE,
    user_id text NOT NULL REFERENCES syntrofic_tex.users(id) ON DELETE CASCADE,
    tool text NOT NULL,
    started_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    used integer NOT NULL DEFAULT 1,
    PRIMARY KEY (project_id, user_id, tool)
);
CREATE INDEX project_mcp_limits_user_idx ON syntrofic_tex.project_mcp_limits(user_id);

CREATE TABLE syntrofic_tex.open_in_resumes (
    token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    request jsonb NOT NULL,
    needs_confirmation boolean NOT NULL,
    expires_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP + interval '10 minutes'
);
CREATE INDEX open_in_resumes_expiry ON syntrofic_tex.open_in_resumes(expires_at);

CREATE TABLE syntrofic_tex.open_in_limits (
    scope bytea PRIMARY KEY CHECK (octet_length(scope) = 32),
    started_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    used integer NOT NULL DEFAULT 1 CHECK (used > 0)
);
CREATE INDEX open_in_limits_started ON syntrofic_tex.open_in_limits(started_at);

CREATE TABLE syntrofic_tex.realtime_tickets (
    session_id text PRIMARY KEY,
    project_id text NOT NULL,
    user_id text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX realtime_tickets_expires ON syntrofic_tex.realtime_tickets (expires_at);

CREATE TABLE syntrofic_tex.realtime_cluster_events (
    id bigserial PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    origin text NOT NULL,
    project_id text NOT NULL,
    payload bytea NOT NULL
);
CREATE INDEX realtime_cluster_events_created ON syntrofic_tex.realtime_cluster_events (created_at);

-- ============================================================================
-- +goose Down
-- ============================================================================
DROP SCHEMA IF EXISTS syntrofic_tex CASCADE;
