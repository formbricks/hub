-- +goose NO TRANSACTION
-- +goose Up
-- Keep each concurrent index in its own migration so a later failure cannot replay a completed index.
CREATE INDEX CONCURRENTLY taxonomy_discovery_retryable_inputs
 ON taxonomy_discovery_inputs(tenant_id,job_id)
 WHERE state IN ('failed','unsupported','incomplete') AND attempts>0 AND attempts<5;

-- +goose Down
DROP INDEX CONCURRENTLY taxonomy_discovery_retryable_inputs;
