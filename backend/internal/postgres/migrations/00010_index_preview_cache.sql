-- +goose Up
ALTER TABLE syntrofic_tex.compile_builds ADD COLUMN cache_key text;
CREATE INDEX compile_builds_preview_cache ON syntrofic_tex.compile_builds
  (project_id, user_id, cache_key, finished_at DESC)
  WHERE status = 'success' AND cache_key IS NOT NULL;

-- +goose Down
DROP INDEX syntrofic_tex.compile_builds_preview_cache;
ALTER TABLE syntrofic_tex.compile_builds DROP COLUMN cache_key;
