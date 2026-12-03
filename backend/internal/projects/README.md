# Go project service

`New(db).Register(mux, userID)` serves the project dashboard JSON, project creation and ZIP import, tags, membership-scoped archive and trash, file tree mutations, settings, metadata and individual and ZIP downloads. The application supplies the authenticated user lookup and CSRF check. The project service also checks membership and edit privileges, and checks cross-project folder and document references before writes.

- `OpenProject(ctx, userID, projectID)` returns the editor project and file tree in the shape used by Ayakaleaf.
- `ReadDocument(ctx, userID, projectID, documentID)` returns the stored text, document version and caller role for use by realtime collaboration.
- `Snapshot(ctx, userID, projectID)` reads the project revision, compiler settings, main document path and attachments consistently. Paths are relative to the project root.
- `SnapshotForCompile(ctx, userID, projectID)` retains private images and the bundled starter image as references with a verified size and SHA-256. `ResolveImage(ctx, file)` reads and verifies image bytes immediately before worker staging.
- `ListTags(ctx, userID)` supplies the original project dashboard's initial tag data.

Project creation uses the original starter templates. The starter JPEG is a built-in fixture, served only to callers who can read the project.

## Invitations and sharing

Owners can invite collaborators, manage member roles and transfer ownership. A Casdoor account with an email verified by its identity provider can accept a personal invitation for that address within 30 days. Users who accept a reusable link become project members. Turning off a link prevents new users from accepting it. The owner manages existing members separately.

The legacy settings API serves the original `/read/{token}` and `/{token}` link formats. A confirmed read-only link grants restricted project access that ends when the owner turns legacy link sharing off. An edit link creates an ordinary editor membership after confirmation. PostgreSQL stores encrypted link values and keyed token lookups.

Configure reusable links with `SYNTROFIC_TEX_SHARING_KEY`, using 32 random bytes encoded as unpadded URL-safe Base64. Configure invitation mail with `SYNTROFIC_TEX_PUBLIC_URL`, `SYNTROFIC_TEX_SMTP_ADDRESS`, `SYNTROFIC_TEX_SMTP_FROM`, and, when required by the relay, `SYNTROFIC_TEX_SMTP_USERNAME` and `SYNTROFIC_TEX_SMTP_PASSWORD`. SMTP uses TLS outside a local unauthenticated loopback relay. Personal invitation pages use the original browser templates and send signed-out recipients through Casdoor.

Public reusable links and legacy read-only links let guests open, compile, and download the linked project without a Casdoor account. A guest's access expires after 24 hours. Closing or changing the applicable link invalidates existing grants and disconnects active guests. Set `SYNTROFIC_TEX_ALLOW_ANONYMOUS_READ_AND_WRITE_SHARING=true` to allow project editing from a legacy edit link. Reusable links grant anonymous read access regardless of the membership role offered to signed-in collaborators.

## ZIP import and private images

The original `/project/new/upload` form sends `name` and `qqfile` as multipart data. Imports support a 50 MiB compressed archive, up to 300 MiB expanded, up to 50 MiB per file and up to 2,000 project entries. The service rejects unsafe paths, symlinks and conflicting names. A single wrapping directory is stripped as in Ayakaleaf. Other relative paths and original file bytes are preserved. Standard platform metadata such as `__MACOSX` and `.DS_Store` is skipped.

Nonimage attachments are private PostgreSQL records. For imported images, use `NewWithImageStore(db, images)` where `images` comes from `ImageStoreFromEnv` (path-style S3 / s3lite in production, or `NewMemoryImageStore` / `NewDirectoryImageStore` in tests). The importer writes original bytes to the private prefix and verifies them with `ReadPrivate` before commit. PostgreSQL retains the object reference. The import returns an error if private image storage is unavailable or rejects a format. It removes staged private objects after a known rollback. Objects are retained on an ambiguous commit outcome to avoid breaking a committed project. Retention and cleanup of objects after successful project edits depend on version history and queued snapshot references. Do not send these originals through the image-service conversion API.

The private protocol is based on internal image-service deployment revision `1525f5f`. Tests use a loopback fixture for it and a separate local PostgreSQL database.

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
