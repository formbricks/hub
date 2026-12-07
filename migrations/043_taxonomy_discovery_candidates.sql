-- +goose Up
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_classification_jobs ADD COLUMN discovery_tree_hash CHAR(64)
 CHECK (discovery_tree_hash ~ '^[a-f0-9]{64}$');
CREATE TABLE taxonomy_discovery_batches (
 job_id UUID NOT NULL,
 tenant_id VARCHAR(255) NOT NULL,
 token UUID NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('completed','failed','unsupported','incomplete')),
 reason VARCHAR(64),
 record_count INTEGER NOT NULL CHECK (record_count BETWEEN 1 AND 32),
 tree_revision BIGINT NOT NULL CHECK (tree_revision > 0),
 provider VARCHAR(512) NOT NULL,
 model VARCHAR(512) NOT NULL,
 usage JSONB NOT NULL CHECK (jsonb_typeof(usage)='object'),
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY(job_id,token),
 FOREIGN KEY(job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE
);
CREATE TABLE taxonomy_discovery_candidates (
 job_id UUID NOT NULL,
 tenant_id VARCHAR(255) NOT NULL,
 id UUID NOT NULL,
 batch_token UUID NOT NULL,
 parent_id UUID,
 label TEXT NOT NULL,
 discarded BOOLEAN NOT NULL DEFAULT FALSE,
 PRIMARY KEY(job_id,id),
 FOREIGN KEY(job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE,
 FOREIGN KEY(job_id,batch_token) REFERENCES taxonomy_discovery_batches(job_id,token) ON DELETE CASCADE,
 CHECK ((discarded AND label='') OR (NOT discarded AND char_length(label) BETWEEN 1 AND 2048 AND btrim(label)<>''))
);
CREATE TABLE taxonomy_discovery_support (
 job_id UUID NOT NULL,
 tenant_id VARCHAR(255) NOT NULL,
 candidate_id UUID NOT NULL,
 feedback_record_id UUID NOT NULL,
 source_hash CHAR(64) NOT NULL CHECK (source_hash ~ '^[a-f0-9]{64}$'),
 evidence JSONB NOT NULL CHECK (jsonb_typeof(evidence)='array' AND jsonb_array_length(evidence)>0),
 PRIMARY KEY(job_id,candidate_id,feedback_record_id),
 FOREIGN KEY(job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE,
 FOREIGN KEY(job_id,candidate_id) REFERENCES taxonomy_discovery_candidates(job_id,id) ON DELETE CASCADE,
 FOREIGN KEY(job_id,feedback_record_id) REFERENCES taxonomy_classification_inputs(job_id,feedback_record_id) ON DELETE CASCADE
);
CREATE INDEX taxonomy_discovery_support_erasure ON taxonomy_discovery_support(job_id,feedback_record_id);

-- Do not lock the job from a source-erasure trigger: workers lock jobs before source rows. A non-key
-- candidate update clears its unsupported derived label without acquiring a parent-job FK lock.
-- Workers observe the discarded marker/hash under their own scope lock and reject stale work.
-- +goose StatementBegin
CREATE FUNCTION taxonomy_discard_unsupported_candidate() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 UPDATE taxonomy_discovery_candidates candidate SET discarded=TRUE,label=''
 WHERE candidate.job_id=OLD.job_id AND candidate.id=OLD.candidate_id AND NOT candidate.discarded
 AND (SELECT count(*) FROM taxonomy_discovery_support support
 WHERE support.job_id=OLD.job_id AND support.candidate_id=OLD.candidate_id)<3;
 RETURN OLD;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER taxonomy_discovery_support_erased AFTER DELETE ON taxonomy_discovery_support
 FOR EACH ROW EXECUTE FUNCTION taxonomy_discard_unsupported_candidate();

-- +goose StatementBegin
CREATE FUNCTION taxonomy_discovery_tree_hash(target_job UUID) RETURNS TEXT LANGUAGE sql STABLE PARALLEL SAFE AS $$
 SELECT encode(sha256(convert_to(COALESCE(string_agg(
 encode(sha256(convert_to(jsonb_build_array(id,parent_id,label,discarded)::text,'UTF8')),'hex'),
 '' ORDER BY id),''),'UTF8')),'hex') FROM taxonomy_discovery_candidates WHERE job_id=target_job;
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION taxonomy_discovery_tree_hash(UUID);
DROP TRIGGER taxonomy_discovery_support_erased ON taxonomy_discovery_support;
DROP FUNCTION taxonomy_discard_unsupported_candidate();
DROP TABLE taxonomy_discovery_support;
DROP TABLE taxonomy_discovery_candidates;
DROP TABLE taxonomy_discovery_batches;
ALTER TABLE taxonomy_classification_jobs DROP COLUMN discovery_tree_hash;
