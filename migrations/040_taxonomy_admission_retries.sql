-- +goose Up
SET LOCAL lock_timeout = '1s';
-- At most one content-free retry record per configured dataset. Settings deletion/purge erases it.
CREATE TABLE taxonomy_classification_admissions (
 tenant_id VARCHAR(255) PRIMARY KEY REFERENCES tenant_settings(tenant_id) ON DELETE CASCADE,
 run_id UUID NOT NULL,
 attempts INTEGER NOT NULL CHECK(attempts BETWEEN 1 AND 16),
 last_attempt_at TIMESTAMPTZ NOT NULL,
 next_attempt_at TIMESTAMPTZ NOT NULL,
 reason VARCHAR(64) NOT NULL CHECK(reason='snapshot_unavailable'),
 CHECK(next_attempt_at > last_attempt_at),
 FOREIGN KEY(run_id,tenant_id) REFERENCES taxonomy_runs(id,tenant_id) ON DELETE CASCADE
);
CREATE INDEX taxonomy_admission_next_attempt ON taxonomy_classification_admissions(next_attempt_at,tenant_id);

-- +goose Down
DROP TABLE taxonomy_classification_admissions;
