-- +goose Up
-- A mutation ID identifies one applied intent within a stable live tree. The ledger and edit commit
-- together, so a lost acknowledgement cannot add a second topic or repeat a structural change.
ALTER TYPE taxonomy_node_event_type_enum ADD VALUE IF NOT EXISTS 'add';
ALTER TYPE taxonomy_node_event_type_enum ADD VALUE IF NOT EXISTS 'move';
CREATE TABLE taxonomy_curation_mutations (
  tenant_id VARCHAR(255) NOT NULL,
  run_id UUID NOT NULL,
  mutation_id UUID NOT NULL,
  operation TEXT NOT NULL,
  request_hash CHAR(64) NOT NULL,
  response JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (run_id, mutation_id),
  FOREIGN KEY (run_id, tenant_id) REFERENCES taxonomy_runs(id, tenant_id) ON DELETE CASCADE,
  CONSTRAINT taxonomy_curation_mutations_tenant_required CHECK (btrim(tenant_id) <> '')
);

-- Curated branches may be shorter than generated trees. Bounded ancestor joins preserve
-- predicate pushdown for Cube while excluding a removed node anywhere on the current path.
CREATE OR REPLACE VIEW taxonomy_current_record_topics AS
SELECT
  m.tenant_id,
  m.feedback_record_id,
  fr.submission_id,
  ar.run_id,
  COALESCE(p3.id, p2.id, p1.id, leaf.id) AS topic_node_id,
  COALESCE(p3.label, p2.label, p1.label, leaf.label) AS topic_label,
  CASE WHEN leaf.level = 2 THEN leaf.id WHEN p1.level = 2 THEN p1.id
       WHEN p2.level = 2 THEN p2.id END AS subtopic_node_id,
  CASE WHEN leaf.level = 2 THEN leaf.label WHEN p1.level = 2 THEN p1.label
       WHEN p2.level = 2 THEN p2.label END AS subtopic_label,
  leaf.id AS leaf_node_id,
  c.is_outlier
FROM taxonomy_active_runs ar
INNER JOIN taxonomy_cluster_memberships m
  ON m.run_id = ar.run_id AND m.tenant_id = ar.tenant_id
INNER JOIN taxonomy_clusters c ON c.id = m.cluster_id AND c.run_id = m.run_id
INNER JOIN taxonomy_nodes leaf
  ON leaf.run_id = m.run_id AND leaf.cluster_id = m.cluster_id
 AND leaf.node_type = 'leaf' AND leaf.removed_at IS NULL
LEFT JOIN taxonomy_nodes p1
  ON p1.run_id = leaf.run_id AND p1.id = leaf.parent_id
 AND p1.node_type <> 'root' AND p1.removed_at IS NULL
LEFT JOIN taxonomy_nodes p2
  ON p2.run_id = leaf.run_id AND p2.id = p1.parent_id
 AND p2.node_type <> 'root' AND p2.removed_at IS NULL
LEFT JOIN taxonomy_nodes p3
  ON p3.run_id = leaf.run_id AND p3.id = p2.parent_id
 AND p3.node_type <> 'root' AND p3.removed_at IS NULL
INNER JOIN taxonomy_nodes root
  ON root.run_id = leaf.run_id AND root.id = COALESCE(p3.parent_id, p2.parent_id, p1.parent_id, leaf.parent_id)
 AND root.node_type = 'root' AND root.removed_at IS NULL
INNER JOIN feedback_records fr ON fr.id = m.feedback_record_id AND fr.tenant_id = m.tenant_id
WHERE ar.scope_type = 'directory'
  AND ar.source_type = '' AND ar.source_id = '' AND ar.field_id = '';

-- +goose Down
-- PostgreSQL enum values stay additive for rollback readers of already recorded edit history.
DROP TABLE taxonomy_curation_mutations;

-- Restore the prior reader contract before removing the mutation ledger.
CREATE OR REPLACE VIEW taxonomy_current_record_topics AS
SELECT
  m.tenant_id,
  m.feedback_record_id,
  fr.submission_id,
  ar.run_id,
  topic.id AS topic_node_id,
  topic.label AS topic_label,
  subtopic.id AS subtopic_node_id,
  subtopic.label AS subtopic_label,
  leaf.id AS leaf_node_id,
  c.is_outlier
FROM taxonomy_active_runs ar
INNER JOIN taxonomy_cluster_memberships m
  ON m.run_id = ar.run_id AND m.tenant_id = ar.tenant_id
INNER JOIN taxonomy_clusters c
  ON c.id = m.cluster_id AND c.run_id = m.run_id
INNER JOIN taxonomy_nodes leaf
  ON leaf.run_id = m.run_id AND leaf.cluster_id = m.cluster_id
 AND leaf.node_type = 'leaf' AND leaf.removed_at IS NULL
INNER JOIN taxonomy_nodes l3
  ON l3.run_id = leaf.run_id AND l3.id = leaf.parent_id AND l3.removed_at IS NULL
INNER JOIN taxonomy_nodes subtopic
  ON subtopic.run_id = l3.run_id AND subtopic.id = l3.parent_id AND subtopic.removed_at IS NULL
INNER JOIN taxonomy_nodes topic
  ON topic.run_id = subtopic.run_id AND topic.id = subtopic.parent_id AND topic.removed_at IS NULL
INNER JOIN taxonomy_nodes root
  ON root.run_id = topic.run_id AND root.id = topic.parent_id
 AND root.node_type = 'root' AND root.removed_at IS NULL
INNER JOIN feedback_records fr
  ON fr.id = m.feedback_record_id AND fr.tenant_id = m.tenant_id
WHERE ar.scope_type = 'directory'
  AND ar.source_type = '' AND ar.source_id = '' AND ar.field_id = '';
