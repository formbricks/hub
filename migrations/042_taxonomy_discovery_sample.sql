-- +goose Up
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_classification_jobs
 ADD COLUMN phase TEXT NOT NULL DEFAULT 'classification' CHECK (phase IN ('discovery','classification')),
 ADD COLUMN discovery_record_count BIGINT NOT NULL DEFAULT 0 CHECK (discovery_record_count BETWEEN 0 AND 10000),
 ADD COLUMN discovery_completed_count BIGINT NOT NULL DEFAULT 0 CHECK (discovery_completed_count >= 0
  AND discovery_completed_count <= discovery_record_count),
 ADD COLUMN discovery_candidate_count BIGINT NOT NULL DEFAULT 0 CHECK (discovery_candidate_count >= 0);

-- Membership references the full-history manifest: deleting an original also erases its discovery
-- work, without copying answer text into a second storage or queue lifetime.
CREATE TABLE taxonomy_discovery_inputs (
 job_id UUID NOT NULL,
 tenant_id VARCHAR(255) NOT NULL,
 feedback_record_id UUID NOT NULL,
 position INTEGER NOT NULL CHECK (position BETWEEN 1 AND 10000),
 state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','completed','failed','unsupported','incomplete')),
 attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 5),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY(job_id,feedback_record_id),
 UNIQUE(job_id,position),
 FOREIGN KEY(job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE,
 FOREIGN KEY(job_id,feedback_record_id) REFERENCES taxonomy_classification_inputs(job_id,feedback_record_id) ON DELETE CASCADE
);
CREATE INDEX taxonomy_discovery_pending ON taxonomy_discovery_inputs(job_id,state,position);

-- +goose Down
DROP TABLE taxonomy_discovery_inputs;
ALTER TABLE taxonomy_classification_jobs
 DROP COLUMN discovery_candidate_count,
 DROP COLUMN discovery_completed_count,
 DROP COLUMN discovery_record_count,
 DROP COLUMN phase;
