-- +goose Up
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_classification_jobs DROP CONSTRAINT taxonomy_classification_jobs_kind_check;
ALTER TABLE taxonomy_classification_jobs ADD CONSTRAINT taxonomy_classification_jobs_kind_check
 CHECK (kind IN ('incoming','refresh','weekly','initial'));

-- +goose Down
-- Draining/removing initial-generation jobs is required before downgrading; no published data is deleted here.
ALTER TABLE taxonomy_classification_jobs DROP CONSTRAINT taxonomy_classification_jobs_kind_check;
ALTER TABLE taxonomy_classification_jobs ADD CONSTRAINT taxonomy_classification_jobs_kind_check
 CHECK (kind IN ('incoming','refresh','weekly'));
