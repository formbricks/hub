-- +goose Up
SET LOCAL lock_timeout = '1s';
DROP INDEX taxonomy_classification_one_open_kind;
CREATE UNIQUE INDEX taxonomy_classification_one_open_kind ON taxonomy_classification_jobs(tenant_id,kind)
 WHERE state IN ('queued','running') OR (state='incomplete' AND reason='processing_budget');

-- +goose Down
DROP INDEX taxonomy_classification_one_open_kind;
CREATE UNIQUE INDEX taxonomy_classification_one_open_kind ON taxonomy_classification_jobs(tenant_id,kind)
 WHERE state IN ('queued','running');
