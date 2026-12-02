# Go project service

`New(db).Register(mux, userID)` serves the project dashboard JSON, project creation, membership-scoped archive and trash, file tree mutations, settings, metadata and individual and ZIP downloads. The application supplies the authenticated user lookup and CSRF check. The project service also checks membership and edit privileges, and checks cross-project folder and document references before writes.

- `OpenProject(ctx, userID, projectID)` returns the editor project and file tree in the shape used by Ayakaleaf.
- `ReadDocument(ctx, userID, projectID, documentID)` returns the stored text, document version and caller role for use by realtime collaboration.
- `Snapshot(ctx, userID, projectID)` returns the project revision, compiler settings, main document path and attachment bytes in one repeatable PostgreSQL read. Paths are relative to the project root.

Project creation uses the original starter templates. The starter JPEG is a built-in fixture, served only to callers who can read the project. Binary upload and ZIP import need the production image and file-storage modules. Invitation and link-sharing flows, tag management, and realtime delivery of file tree and metadata changes are separate migration work.

The starter files are copied from [Ayakaleaf templates](../../../services/web/app/templates/project_files/). The compressed command catalog is generated from the original [package mapping](../../../services/web/app/src/Features/Metadata/packageMapping.mjs). After updating the upstream reference, regenerate it from the repository root.

```sh
node --input-type=module -e "import mapping from './services/web/app/src/Features/Metadata/packageMapping.mjs'; process.stdout.write(JSON.stringify(mapping))" |
  gzip -n -9 > backend/internal/projects/templates/package-metadata.json.gz
```

The integration test runs the normal migrations, creates disposable users and projects, and exercises the actual Go HTTP routes against PostgreSQL. Set a connection string for a disposable local database before running from `backend/`.

```sh
SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL='<local PostgreSQL DSN>' \
  go test -race ./internal/projects
```
