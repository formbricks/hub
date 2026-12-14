-- +goose Up
ALTER TABLE taxonomy_classification_jobs
 ADD COLUMN budget_compute_batch_limit bigint NOT NULL DEFAULT 1000 CHECK (budget_compute_batch_limit BETWEEN 1 AND 100000),
 ADD COLUMN budget_active_milliseconds_limit bigint NOT NULL DEFAULT 1800000 CHECK (budget_active_milliseconds_limit BETWEEN 1 AND 86400000),
 ADD COLUMN budget_compute_batches bigint NOT NULL DEFAULT 0 CHECK (budget_compute_batches >= 0),
 ADD COLUMN budget_active_milliseconds bigint NOT NULL DEFAULT 0 CHECK (budget_active_milliseconds >= 0),
 ADD COLUMN total_compute_batches bigint NOT NULL DEFAULT 0 CHECK (total_compute_batches >= budget_compute_batches),
 ADD COLUMN total_active_milliseconds bigint NOT NULL DEFAULT 0 CHECK (total_active_milliseconds >= budget_active_milliseconds),
 ADD COLUMN resume_count bigint NOT NULL DEFAULT 0 CHECK (resume_count >= 0);
ALTER TABLE taxonomy_classification_leases ADD COLUMN compute_admitted_at timestamptz;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM taxonomy_classification_jobs WHERE state IN ('queued','running')
 OR (state='incomplete' AND reason='processing_budget')) THEN
  RAISE EXCEPTION 'Drain or invalidate pending taxonomy processing windows before downgrading';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE taxonomy_classification_leases DROP COLUMN compute_admitted_at;
ALTER TABLE taxonomy_classification_jobs
 DROP COLUMN budget_compute_batch_limit, DROP COLUMN budget_active_milliseconds_limit,
 DROP COLUMN budget_compute_batches, DROP COLUMN budget_active_milliseconds,
 DROP COLUMN total_compute_batches, DROP COLUMN total_active_milliseconds, DROP COLUMN resume_count;
