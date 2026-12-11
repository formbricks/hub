-- +goose Up
-- A persisted due time survives worker restarts and rotates failed admissions out of bounded sweeps.
-- The receiving run is part of the reference; a replacement tree starts its own weekly interval.
CREATE TABLE taxonomy_weekly_schedules (
 tenant_id VARCHAR(255) PRIMARY KEY CHECK (btrim(tenant_id) <> ''),
 run_id UUID NOT NULL,
 next_due_at TIMESTAMPTZ NOT NULL,
 last_attempt_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 attempts SMALLINT NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 16),
 FOREIGN KEY (run_id,tenant_id) REFERENCES taxonomy_runs(id,tenant_id) ON DELETE CASCADE
);
CREATE INDEX taxonomy_weekly_schedules_due ON taxonomy_weekly_schedules(next_due_at,tenant_id);
CREATE INDEX taxonomy_weekly_publications ON taxonomy_classification_jobs
 (tenant_id,run_id,updated_at DESC,id DESC) WHERE kind='weekly' AND state='completed';

-- +goose Down
DROP INDEX taxonomy_weekly_publications;
DROP TABLE taxonomy_weekly_schedules;
