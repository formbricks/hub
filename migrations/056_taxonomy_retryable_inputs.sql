-- +goose NO TRANSACTION
-- +goose Up
-- Job polling reads retry eligibility through bounded indexed EXISTS, never a whole manifest scan.
CREATE INDEX CONCURRENTLY taxonomy_classification_retryable_inputs
 ON taxonomy_classification_inputs(tenant_id,job_id)
 WHERE state IN ('failed','unsupported','incomplete') AND attempts>0 AND attempts<5;
CREATE INDEX CONCURRENTLY taxonomy_discovery_retryable_inputs
 ON taxonomy_discovery_inputs(tenant_id,job_id)
 WHERE state IN ('failed','unsupported','incomplete') AND attempts>0 AND attempts<5;

-- +goose Down
DROP INDEX CONCURRENTLY taxonomy_discovery_retryable_inputs;
DROP INDEX CONCURRENTLY taxonomy_classification_retryable_inputs;
