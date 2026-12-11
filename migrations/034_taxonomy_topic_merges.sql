-- +goose Up
SET LOCAL lock_timeout = '1s';
ALTER TYPE taxonomy_node_event_type_enum ADD VALUE IF NOT EXISTS 'merge';
ALTER TABLE taxonomy_nodes ADD COLUMN matching_synonyms TEXT[] NOT NULL DEFAULT '{}'
 CHECK (cardinality(matching_synonyms) <= 10000);
CREATE TABLE taxonomy_topic_redirects (
 run_id UUID NOT NULL,
 tenant_id VARCHAR(255) NOT NULL CHECK (btrim(tenant_id) <> ''),
 source_topic_id UUID NOT NULL,
 target_topic_id UUID NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY (run_id, source_topic_id),
 FOREIGN KEY (run_id, tenant_id) REFERENCES taxonomy_runs(id, tenant_id) ON DELETE CASCADE,
 FOREIGN KEY (source_topic_id, run_id) REFERENCES taxonomy_nodes(id, run_id) ON DELETE CASCADE,
 FOREIGN KEY (target_topic_id, run_id) REFERENCES taxonomy_nodes(id, run_id) ON DELETE CASCADE,
 CHECK (source_topic_id <> target_topic_id)
);
CREATE INDEX taxonomy_topic_redirects_target ON taxonomy_topic_redirects(run_id, target_topic_id);

-- +goose Down
-- The merge event enum stays additive, preserving already recorded history.
DROP TABLE taxonomy_topic_redirects;
ALTER TABLE taxonomy_nodes DROP COLUMN IF EXISTS matching_synonyms;
