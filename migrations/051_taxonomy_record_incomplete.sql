-- +goose Up
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_record_processing DROP CONSTRAINT taxonomy_record_processing_state_check;
ALTER TABLE taxonomy_record_processing ADD CONSTRAINT taxonomy_record_processing_state_check
 CHECK (state IN ('completed', 'pending', 'failed', 'incomplete', 'unsupported')) NOT VALID;
ALTER TABLE taxonomy_record_processing VALIDATE CONSTRAINT taxonomy_record_processing_state_check;

-- +goose Down
SET LOCAL lock_timeout = '1s';
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM taxonomy_record_processing WHERE state='incomplete') THEN
  RAISE EXCEPTION 'retain per-original incomplete outcomes; resolve them before downgrading';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE taxonomy_record_processing DROP CONSTRAINT taxonomy_record_processing_state_check;
ALTER TABLE taxonomy_record_processing ADD CONSTRAINT taxonomy_record_processing_state_check
 CHECK (state IN ('completed', 'pending', 'failed', 'unsupported')) NOT VALID;
ALTER TABLE taxonomy_record_processing VALIDATE CONSTRAINT taxonomy_record_processing_state_check;
