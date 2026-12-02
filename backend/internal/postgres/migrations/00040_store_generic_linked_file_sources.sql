-- +goose Up
ALTER TABLE syntrofic_tex.project_entries DROP CONSTRAINT project_entries_check4;
ALTER TABLE syntrofic_tex.project_entries ADD CONSTRAINT project_entries_linked_reference_check
    CHECK (linked_reference IS NULL OR (kind='file'
        AND jsonb_typeof(linked_reference)='object'
        AND linked_reference ?& ARRAY['provider','importedAt']
        AND CASE linked_reference->>'provider'
            WHEN 'zotero' THEN linked_reference ? 'importer_id'
            WHEN 'mendeley' THEN linked_reference ? 'importer_id'
            WHEN 'url' THEN linked_reference ? 'url'
            WHEN 'project_file' THEN linked_reference ?& ARRAY['source_project_id','source_entity_path']
            WHEN 'project_output_file' THEN linked_reference ?& ARRAY['source_project_id','source_output_file_path']
            ELSE false
        END));

-- +goose Down
ALTER TABLE syntrofic_tex.project_entries DROP CONSTRAINT project_entries_linked_reference_check;
ALTER TABLE syntrofic_tex.project_entries ADD CONSTRAINT project_entries_check4
    CHECK (linked_reference IS NULL OR (kind='file'
        AND jsonb_typeof(linked_reference)='object'
        AND linked_reference ?& ARRAY['provider','importer_id','importedAt']
        AND linked_reference->>'provider' IN ('zotero','mendeley')));
