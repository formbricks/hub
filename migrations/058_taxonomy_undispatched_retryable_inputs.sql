-- +goose NO TRANSACTION
-- +goose Up
-- Permanent provider failures can stop originals before dispatch (attempts=0).
-- Keep job polling's retry-eligibility EXISTS indexed for those outcomes too.
CREATE INDEX CONCURRENTLY taxonomy_classification_resumable_inputs
 ON taxonomy_classification_inputs(tenant_id,job_id)
 WHERE state IN ('failed','unsupported','incomplete') AND attempts<5;
DROP INDEX CONCURRENTLY taxonomy_classification_retryable_inputs;

-- +goose Down
CREATE INDEX CONCURRENTLY taxonomy_classification_retryable_inputs
 ON taxonomy_classification_inputs(tenant_id,job_id)
 WHERE state IN ('failed','unsupported','incomplete') AND attempts>0 AND attempts<5;
DROP INDEX CONCURRENTLY taxonomy_classification_resumable_inputs;
