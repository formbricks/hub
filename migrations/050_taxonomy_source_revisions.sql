-- +goose Up
SET LOCAL lock_timeout = '1s';
-- One durable identity per original, independent from whether its pending receipt was acknowledged.
-- No answer text is retained; feedback erasure cascades this metadata too.
CREATE TABLE taxonomy_classification_source_versions (
 tenant_id VARCHAR(255) NOT NULL,
 feedback_record_id UUID NOT NULL,
 version BIGINT NOT NULL CHECK(version > 0),
 PRIMARY KEY(tenant_id,feedback_record_id),
 FOREIGN KEY(feedback_record_id,tenant_id) REFERENCES feedback_records(id,tenant_id) ON DELETE CASCADE
);
INSERT INTO taxonomy_classification_source_versions(tenant_id,feedback_record_id,version)
 SELECT tenant_id,feedback_record_id,version FROM taxonomy_classification_changes;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION record_taxonomy_classification_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE current_version BIGINT;
BEGIN
 IF taxonomy_original_answer_text(NEW) IS NULL THEN
  DELETE FROM taxonomy_classification_changes WHERE tenant_id=NEW.tenant_id AND feedback_record_id=NEW.id;
  RETURN NEW;
 END IF;
 IF TG_OP='UPDATE' AND taxonomy_classification_input_hash(NEW)=taxonomy_classification_input_hash(OLD) THEN
  RETURN NEW;
 END IF;
 INSERT INTO taxonomy_classification_changes(tenant_id,feedback_record_id) VALUES(NEW.tenant_id,NEW.id)
 ON CONFLICT(tenant_id,feedback_record_id) DO UPDATE SET version=EXCLUDED.version,claimed_job_id=NULL,updated_at=clock_timestamp()
 RETURNING version INTO current_version;
 INSERT INTO taxonomy_classification_source_versions(tenant_id,feedback_record_id,version)
 VALUES(NEW.tenant_id,NEW.id,current_version)
 ON CONFLICT(tenant_id,feedback_record_id) DO UPDATE SET version=EXCLUDED.version;
 RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM taxonomy_classification_jobs WHERE state IN ('queued','running')
  OR (state='incomplete' AND reason='processing_budget')) THEN
  RAISE EXCEPTION 'drain or explicitly retire frozen taxonomy work before dropping durable source revisions';
 END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION record_taxonomy_classification_change() RETURNS trigger LANGUAGE plpgsql AS $$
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
DROP TABLE taxonomy_classification_source_versions;
