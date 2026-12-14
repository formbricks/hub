-- +goose Up
SET LOCAL lock_timeout = '1s';
-- One coalesced receipt per original, with no copied text. A source writer already holds its
-- feedback row before updating this receipt. Consumers take source locks before receipt locks too.
CREATE TABLE taxonomy_classification_changes (
 tenant_id VARCHAR(255) NOT NULL,
 feedback_record_id UUID NOT NULL,
 version BIGSERIAL NOT NULL,
 claimed_job_id UUID,
 created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,feedback_record_id),
 FOREIGN KEY(feedback_record_id,tenant_id) REFERENCES feedback_records(id,tenant_id) ON DELETE CASCADE,
 FOREIGN KEY(claimed_job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id)
  ON DELETE SET NULL (claimed_job_id)
);
CREATE INDEX taxonomy_classification_unclaimed ON taxonomy_classification_changes(tenant_id,version,feedback_record_id)
 WHERE claimed_job_id IS NULL;
CREATE INDEX taxonomy_classification_claimed_job ON taxonomy_classification_changes(claimed_job_id,tenant_id)
 WHERE claimed_job_id IS NOT NULL;
ALTER TABLE taxonomy_classification_inputs ADD COLUMN change_version BIGINT CHECK(change_version > 0);

-- +goose StatementBegin
CREATE FUNCTION record_taxonomy_classification_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF taxonomy_original_answer_text(NEW) IS NULL THEN
  DELETE FROM taxonomy_classification_changes WHERE tenant_id=NEW.tenant_id AND feedback_record_id=NEW.id;
  RETURN NEW;
 END IF;
 IF TG_OP='UPDATE' AND taxonomy_classification_input_hash(NEW)=taxonomy_classification_input_hash(OLD) THEN
  RETURN NEW;
 END IF;
 INSERT INTO taxonomy_classification_changes(tenant_id,feedback_record_id) VALUES(NEW.tenant_id,NEW.id)
 ON CONFLICT(tenant_id,feedback_record_id) DO UPDATE SET version=EXCLUDED.version,claimed_job_id=NULL,updated_at=clock_timestamp();
 RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER feedback_records_taxonomy_change AFTER INSERT OR UPDATE ON feedback_records
 FOR EACH ROW EXECUTE FUNCTION record_taxonomy_classification_change();

-- +goose Down
DROP TRIGGER feedback_records_taxonomy_change ON feedback_records;
DROP FUNCTION record_taxonomy_classification_change();
ALTER TABLE taxonomy_classification_inputs DROP COLUMN change_version;
DROP TABLE taxonomy_classification_changes;
