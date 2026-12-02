-- +goose Up
ALTER TABLE syntrofic_tex.history_entries ADD COLUMN linked_reference jsonb;

UPDATE syntrofic_tex.history_entries history
   SET linked_reference = entry.linked_reference
  FROM syntrofic_tex.project_entries entry
 WHERE (history.project_id, history.entry_id) = (entry.project_id, entry.id)
   AND entry.linked_reference IS NOT NULL;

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

-- +goose Down
DROP TRIGGER preserve_linked_reference_history ON syntrofic_tex.history_entries;
DROP FUNCTION syntrofic_tex.capture_linked_reference_history();
ALTER TABLE syntrofic_tex.history_entries DROP COLUMN linked_reference;
