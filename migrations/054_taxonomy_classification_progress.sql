-- +goose Up
-- Serialize bootstrap with any workers already using this feature branch.
LOCK TABLE taxonomy_classification_jobs, taxonomy_classification_inputs IN SHARE ROW EXCLUSIVE MODE;
ALTER TABLE taxonomy_classification_jobs ADD COLUMN reconciled_erased_count BIGINT NOT NULL DEFAULT 0,
 ADD COLUMN provider_retry_count INTEGER NOT NULL DEFAULT 0;
UPDATE taxonomy_classification_jobs job SET reconciled_erased_count=GREATEST(0,record_count-(
 SELECT count(*) FROM taxonomy_classification_inputs input WHERE input.tenant_id=job.tenant_id AND input.job_id=job.id))
 WHERE state IN ('completed','failed','unsupported') OR (state='incomplete' AND reason<>'processing_budget');
-- Counters live separately from job locks: source erasure must never wait for a job while holding
-- its original row. Statement transitions aggregate only the changed page, not the entire manifest.
CREATE TABLE taxonomy_classification_progress (
 job_id UUID PRIMARY KEY,
 tenant_id VARCHAR(255) NOT NULL,
 pending BIGINT NOT NULL DEFAULT 0 CHECK(pending >= 0),
 completed BIGINT NOT NULL DEFAULT 0 CHECK(completed >= 0),
 failed BIGINT NOT NULL DEFAULT 0 CHECK(failed >= 0),
 unsupported BIGINT NOT NULL DEFAULT 0 CHECK(unsupported >= 0),
 incomplete BIGINT NOT NULL DEFAULT 0 CHECK(incomplete >= 0),
 FOREIGN KEY(job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE
);
INSERT INTO taxonomy_classification_progress(job_id,tenant_id,pending,completed,failed,unsupported,incomplete)
 SELECT job.id,job.tenant_id,count(input.feedback_record_id) FILTER(WHERE input.state='pending'),
 count(input.feedback_record_id) FILTER(WHERE input.state='completed'),
 count(input.feedback_record_id) FILTER(WHERE input.state='failed'),
 count(input.feedback_record_id) FILTER(WHERE input.state='unsupported'),
 count(input.feedback_record_id) FILTER(WHERE input.state='incomplete')
 FROM taxonomy_classification_jobs job LEFT JOIN taxonomy_classification_inputs input
 ON input.job_id=job.id AND input.tenant_id=job.tenant_id GROUP BY job.id,job.tenant_id;

-- +goose StatementBegin
CREATE FUNCTION initialize_taxonomy_classification_progress() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO taxonomy_classification_progress(job_id,tenant_id) VALUES(NEW.id,NEW.tenant_id);
 RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER taxonomy_classification_progress_initialize AFTER INSERT ON taxonomy_classification_jobs
 FOR EACH ROW EXECUTE FUNCTION initialize_taxonomy_classification_progress();

-- +goose StatementBegin
CREATE FUNCTION update_taxonomy_classification_progress() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE changed_rows TEXT;
BEGIN
 -- These are fixed trigger relation names, never data or SQL supplied by a caller.
 IF TG_OP='INSERT' THEN changed_rows := 'SELECT job_id,tenant_id,state,1 AS delta FROM new_inputs';
 ELSIF TG_OP='DELETE' THEN changed_rows := 'SELECT job_id,tenant_id,state,-1 AS delta FROM old_inputs';
 ELSE changed_rows := 'SELECT job_id,tenant_id,state,1 AS delta FROM new_inputs UNION ALL SELECT job_id,tenant_id,state,-1 AS delta FROM old_inputs';
 END IF;
 EXECUTE 'UPDATE taxonomy_classification_progress progress SET
 pending=progress.pending+changes.pending,completed=progress.completed+changes.completed,
 failed=progress.failed+changes.failed,unsupported=progress.unsupported+changes.unsupported,
 incomplete=progress.incomplete+changes.incomplete FROM (
 SELECT job_id,tenant_id,COALESCE(sum(delta) FILTER(WHERE state=''pending''),0) AS pending,
 COALESCE(sum(delta) FILTER(WHERE state=''completed''),0) AS completed,
 COALESCE(sum(delta) FILTER(WHERE state=''failed''),0) AS failed,
 COALESCE(sum(delta) FILTER(WHERE state=''unsupported''),0) AS unsupported,
 COALESCE(sum(delta) FILTER(WHERE state=''incomplete''),0) AS incomplete
 FROM ('||changed_rows||') rows GROUP BY job_id,tenant_id) changes
 WHERE progress.job_id=changes.job_id AND progress.tenant_id=changes.tenant_id
 AND (changes.pending<>0 OR changes.completed<>0 OR changes.failed<>0 OR changes.unsupported<>0 OR changes.incomplete<>0)';
 RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER taxonomy_classification_progress_insert AFTER INSERT ON taxonomy_classification_inputs
 REFERENCING NEW TABLE AS new_inputs FOR EACH STATEMENT EXECUTE FUNCTION update_taxonomy_classification_progress();
CREATE TRIGGER taxonomy_classification_progress_update AFTER UPDATE ON taxonomy_classification_inputs
 REFERENCING OLD TABLE AS old_inputs NEW TABLE AS new_inputs FOR EACH STATEMENT EXECUTE FUNCTION update_taxonomy_classification_progress();
CREATE TRIGGER taxonomy_classification_progress_delete AFTER DELETE ON taxonomy_classification_inputs
 REFERENCING OLD TABLE AS old_inputs FOR EACH STATEMENT EXECUTE FUNCTION update_taxonomy_classification_progress();

-- +goose Down
DROP TRIGGER taxonomy_classification_progress_delete ON taxonomy_classification_inputs;
DROP TRIGGER taxonomy_classification_progress_update ON taxonomy_classification_inputs;
DROP TRIGGER taxonomy_classification_progress_insert ON taxonomy_classification_inputs;
DROP FUNCTION update_taxonomy_classification_progress();
DROP TRIGGER taxonomy_classification_progress_initialize ON taxonomy_classification_jobs;
DROP FUNCTION initialize_taxonomy_classification_progress();
DROP TABLE taxonomy_classification_progress;

ALTER TABLE taxonomy_classification_jobs DROP COLUMN reconciled_erased_count, DROP COLUMN provider_retry_count;
