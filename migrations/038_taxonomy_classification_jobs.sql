-- +goose Up
SET LOCAL lock_timeout = '1s';
CREATE TABLE taxonomy_classification_jobs (
 id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
 tenant_id VARCHAR(255) NOT NULL CHECK (btrim(tenant_id) <> ''),
 run_id UUID NOT NULL,
 tree_id UUID NOT NULL,
 tree_revision BIGINT NOT NULL CHECK (tree_revision > 0),
 tree_hash CHAR(64) NOT NULL CHECK (tree_hash ~ '^[a-f0-9]{64}$'),
 kind TEXT NOT NULL CHECK (kind IN ('incoming','refresh','weekly')),
 state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','running','completed','failed','stale','incomplete','unsupported')),
 actor_id VARCHAR(255) NOT NULL CHECK (btrim(actor_id) <> ''),
 configuration_revision BIGINT NOT NULL CHECK (configuration_revision >= 0),
 graph_id VARCHAR(255),
 graph_revision BIGINT NOT NULL CHECK (graph_revision >= 0),
 context_document JSONB NOT NULL CHECK (jsonb_typeof(context_document)='object'),
 record_count BIGINT NOT NULL DEFAULT 0 CHECK (record_count >= 0),
 completed_count BIGINT NOT NULL DEFAULT 0 CHECK (completed_count >= 0),
 failed_count BIGINT NOT NULL DEFAULT 0 CHECK (failed_count >= 0),
 excluded_count BIGINT NOT NULL DEFAULT 0 CHECK (excluded_count >= 0),
 reason VARCHAR(64) CHECK (reason ~ '^[a-z][a-z0-9_]{0,63}$'),
 cutoff TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 UNIQUE(id,tenant_id),
 FOREIGN KEY(run_id,tenant_id) REFERENCES taxonomy_runs(id,tenant_id) ON DELETE CASCADE,
 FOREIGN KEY(tree_id,run_id) REFERENCES taxonomy_nodes(id,run_id) ON DELETE CASCADE,
 CHECK ((graph_id IS NULL AND graph_revision=0) OR (graph_id IS NOT NULL AND btrim(graph_id)<>''))
);
CREATE UNIQUE INDEX taxonomy_classification_one_open_kind ON taxonomy_classification_jobs(tenant_id,kind)
 WHERE state IN ('queued','running');
CREATE INDEX taxonomy_classification_runnable ON taxonomy_classification_jobs(updated_at,id)
 WHERE state IN ('queued','running');
CREATE INDEX taxonomy_classification_history ON taxonomy_classification_jobs(tenant_id,created_at DESC,id);

-- Every coalesced caller has a durable retry receipt, including after the shared job completes.
CREATE TABLE taxonomy_classification_requests (
 tenant_id VARCHAR(255) NOT NULL,
 request_id UUID NOT NULL,
 job_id UUID NOT NULL,
 request_hash CHAR(64) NOT NULL CHECK (request_hash ~ '^[a-f0-9]{64}$'),
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY(tenant_id,request_id),
 FOREIGN KEY(job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE
);
CREATE INDEX taxonomy_classification_request_job ON taxonomy_classification_requests(job_id,tenant_id);

-- Frozen membership and hashes only; answers remain in their authoritative source. Physical erasure
-- cascades into staging, and publication rechecks current source and applied configuration.
CREATE TABLE taxonomy_classification_inputs (
 job_id UUID NOT NULL,
 tenant_id VARCHAR(255) NOT NULL,
 feedback_record_id UUID NOT NULL,
 source_hash CHAR(64) NOT NULL CHECK (source_hash ~ '^[a-f0-9]{64}$'),
 input_hash CHAR(64) NOT NULL CHECK (input_hash ~ '^[a-f0-9]{64}$'),
 state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','completed','failed','unsupported','incomplete')),
 attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 5),
 result JSONB CHECK (jsonb_typeof(result)='object'),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY(job_id,feedback_record_id),
 FOREIGN KEY(job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE,
 FOREIGN KEY(feedback_record_id,tenant_id) REFERENCES feedback_records(id,tenant_id) ON DELETE CASCADE
);
CREATE INDEX taxonomy_classification_pending ON taxonomy_classification_inputs(job_id,state,feedback_record_id);
CREATE INDEX taxonomy_classification_input_erasure ON taxonomy_classification_inputs(feedback_record_id,tenant_id);

-- A publisher owns a bounded batch lease, not a provider call inside a SQL transaction. Its opaque
-- token fences late workers; releasing between batches permits incoming work during long Refreshes.
CREATE TABLE taxonomy_classification_leases (
 tenant_id VARCHAR(255) PRIMARY KEY,
 job_id UUID NOT NULL,
 token UUID NOT NULL,
 expires_at TIMESTAMPTZ NOT NULL,
 FOREIGN KEY(job_id,tenant_id) REFERENCES taxonomy_classification_jobs(id,tenant_id) ON DELETE CASCADE
);

-- +goose StatementBegin
CREATE FUNCTION taxonomy_classification_input_hash(fr feedback_records) RETURNS TEXT
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT encode(sha256(convert_to(jsonb_build_array(taxonomy_original_answer_text(fr),fr.field_label,
 fr.value_text_translated)::text,'UTF8')),'hex');
$$;
-- +goose StatementEnd

-- Hash each node before aggregation, so long historical labels and aliases do not multiply the
-- aggregate's memory. This also fences writes by older replicas that cannot bump curation_revision.
-- +goose StatementBegin
CREATE FUNCTION taxonomy_classification_tree_hash(target_run UUID) RETURNS TEXT
LANGUAGE sql STABLE PARALLEL SAFE AS $$
 SELECT encode(sha256(convert_to(COALESCE(string_agg(
 encode(sha256(convert_to(jsonb_build_array(id,parent_id,node_type,label,matching_synonyms)::text,'UTF8')),'hex'),
 '' ORDER BY id),''),'UTF8')),'hex') FROM taxonomy_nodes WHERE run_id=target_run AND removed_at IS NULL;
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION taxonomy_classification_input_hash(feedback_records);
DROP FUNCTION IF EXISTS taxonomy_classification_tree_hash(UUID);
DROP TABLE taxonomy_classification_leases;
DROP TABLE taxonomy_classification_inputs;
DROP TABLE IF EXISTS taxonomy_classification_requests;
DROP TABLE taxonomy_classification_jobs;
