-- +goose Up
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_classification_jobs DROP CONSTRAINT taxonomy_classification_jobs_kind_check;
ALTER TABLE taxonomy_classification_jobs ADD CONSTRAINT taxonomy_classification_jobs_kind_check
 CHECK (kind IN ('incoming','refresh','weekly','initial','draft','draft_catchup'));

CREATE TABLE taxonomy_drafts (
 id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
 tenant_id VARCHAR(255) NOT NULL CHECK (btrim(tenant_id)<>''),
 run_id UUID NOT NULL,
 base_run_id UUID NOT NULL,
 CONSTRAINT taxonomy_draft_distinct_runs CHECK (run_id<>base_run_id),
 base_tree_id UUID NOT NULL,
 base_revision BIGINT NOT NULL CHECK (base_revision>0),
 base_hash CHAR(64) NOT NULL CHECK (base_hash ~ '^[a-f0-9]{64}$'),
 job_id UUID NOT NULL,
 generation_job_id UUID NOT NULL,
 state TEXT NOT NULL CHECK (state IN ('building','ready','applying','applied','discarded','failed','stale')),
 created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 UNIQUE(id,tenant_id),
 UNIQUE(run_id,tenant_id),
 FOREIGN KEY(run_id,tenant_id) REFERENCES taxonomy_runs(id,tenant_id) ON DELETE CASCADE,
 FOREIGN KEY(base_run_id,tenant_id) REFERENCES taxonomy_runs(id,tenant_id) ON DELETE CASCADE,
 FOREIGN KEY(base_tree_id,base_run_id) REFERENCES taxonomy_nodes(id,run_id) ON DELETE CASCADE,
 FOREIGN KEY(job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE,
 FOREIGN KEY(generation_job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX taxonomy_one_open_draft ON taxonomy_drafts(tenant_id)
 WHERE state IN ('building','ready','applying');

CREATE INDEX taxonomy_draft_current_review ON taxonomy_drafts(tenant_id,base_run_id,created_at DESC,id DESC)
 WHERE state NOT IN ('applied','discarded');

CREATE TABLE taxonomy_draft_requests (
 tenant_id VARCHAR(255) NOT NULL,
 mutation_id UUID NOT NULL,
 draft_id UUID NOT NULL,
 actor_id VARCHAR(255) NOT NULL CHECK (btrim(actor_id)<>''),
 operation TEXT NOT NULL CHECK (operation IN ('create','apply','discard')),
 request_hash CHAR(64) NOT NULL CHECK (request_hash ~ '^[a-f0-9]{64}$'),
 created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(tenant_id,mutation_id),
 FOREIGN KEY(draft_id,tenant_id) REFERENCES taxonomy_drafts(id,tenant_id) ON DELETE CASCADE
);
CREATE INDEX taxonomy_draft_request_owner ON taxonomy_draft_requests(draft_id,tenant_id);

-- +goose Down
-- Refuse downgrade while draft jobs remain; never erase user drafts automatically.
ALTER TABLE taxonomy_classification_jobs DROP CONSTRAINT taxonomy_classification_jobs_kind_check;
ALTER TABLE taxonomy_classification_jobs ADD CONSTRAINT taxonomy_classification_jobs_kind_check
 CHECK (kind IN ('incoming','refresh','weekly','initial'));
DROP TABLE taxonomy_draft_requests;
DROP TABLE taxonomy_drafts;
