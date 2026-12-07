-- +goose Up
SET LOCAL lock_timeout = '1s';
-- Schema-only upgrade. Adoption is explicit per dataset after old Hub replicas drain; no feedback
-- backfill holds the DDL locks. The fallback view exposes eligible existing links until then.
ALTER TABLE taxonomy_runs ADD COLUMN assignments_adopted_at TIMESTAMPTZ;

-- +goose StatementBegin
CREATE FUNCTION taxonomy_original_answer_text(fr feedback_records) RETURNS TEXT
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT CASE
	WHEN fr.metadata->>'question_type' = 'openText' THEN fr.value_text
	WHEN fr.metadata->>'answer_origin' = 'write_in'
	 AND fr.metadata->>'question_type' IN ('multipleChoiceSingle', 'multipleChoiceMulti') THEN fr.value_text
	WHEN fr.metadata->>'answer_origin' = 'write_in'
	 AND fr.metadata->>'question_type' = 'ranking'
	 AND jsonb_typeof(fr.metadata->'other_text') = 'string' THEN fr.metadata->>'other_text'
	WHEN fr.source_type <> 'formbricks_survey' AND fr.field_type = 'text'
	 AND NULLIF(fr.metadata->>'question_type', '') IS NULL THEN fr.value_text
	ELSE NULL END;
$$;
-- +goose StatementEnd

CREATE TABLE taxonomy_topic_assignments (
 run_id UUID NOT NULL,
 tenant_id VARCHAR(255) NOT NULL CHECK (btrim(tenant_id) <> ''),
 feedback_record_id UUID NOT NULL,
 topic_id UUID NOT NULL,
 provenance TEXT NOT NULL CHECK (provenance IN ('legacy', 'verified')),
 source_hash TEXT NOT NULL CHECK (source_hash ~ '^[a-f0-9]{64}$'),
 evidence JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(evidence) = 'array'),
 matched_tree_revision BIGINT,
 graph_id VARCHAR(255),
 context_revision BIGINT,
 provider TEXT,
 model TEXT,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY (run_id, feedback_record_id, topic_id),
 FOREIGN KEY (run_id, tenant_id) REFERENCES taxonomy_runs(id, tenant_id) ON DELETE CASCADE,
 FOREIGN KEY (feedback_record_id, tenant_id) REFERENCES feedback_records(id, tenant_id) ON DELETE CASCADE,
 FOREIGN KEY (topic_id, run_id) REFERENCES taxonomy_nodes(id, run_id) ON DELETE CASCADE,
 CONSTRAINT taxonomy_topic_assignments_provenance_fields CHECK ((provenance = 'legacy' AND evidence = '[]'::jsonb AND matched_tree_revision IS NULL
          AND graph_id IS NULL AND context_revision IS NULL AND provider IS NULL AND model IS NULL)
     OR (provenance = 'verified' AND jsonb_array_length(evidence) > 0 AND matched_tree_revision IS NOT NULL AND matched_tree_revision > 0
          AND graph_id IS NOT NULL AND btrim(graph_id) <> '' AND context_revision IS NOT NULL AND context_revision >= 0 AND provider IS NOT NULL AND btrim(provider) <> '' AND model IS NOT NULL AND btrim(model) <> ''))
);
CREATE INDEX taxonomy_topic_assignments_topic_records ON taxonomy_topic_assignments(run_id, topic_id, feedback_record_id);
CREATE INDEX taxonomy_topic_assignments_source ON taxonomy_topic_assignments(feedback_record_id, tenant_id);

-- A compatibility choice is stored when the tree is adopted/published, never during a read. It is
-- not a business primary topic and does not constrain the plural direct assignments.
CREATE TABLE taxonomy_record_selections (
 run_id UUID NOT NULL,
 tenant_id VARCHAR(255) NOT NULL,
 feedback_record_id UUID NOT NULL,
 topic_id UUID NOT NULL,
 PRIMARY KEY(run_id, feedback_record_id),
 FOREIGN KEY (run_id, tenant_id) REFERENCES taxonomy_runs(id, tenant_id) ON DELETE CASCADE,
 FOREIGN KEY (feedback_record_id, tenant_id) REFERENCES feedback_records(id, tenant_id) ON DELETE CASCADE,
 FOREIGN KEY (topic_id, run_id) REFERENCES taxonomy_nodes(id, run_id) ON DELETE CASCADE
);

CREATE INDEX taxonomy_record_selections_source ON taxonomy_record_selections(feedback_record_id, tenant_id);

CREATE TABLE taxonomy_record_processing (
 run_id UUID NOT NULL,
 tenant_id VARCHAR(255) NOT NULL,
 feedback_record_id UUID NOT NULL,
 source_hash TEXT NOT NULL CHECK (source_hash ~ '^[a-f0-9]{64}$'),
 state TEXT NOT NULL CHECK (state IN ('completed', 'pending', 'failed', 'unsupported')),
 reason VARCHAR(64) CHECK (reason ~ '^[a-z][a-z0-9_]{0,63}$'),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY(run_id, feedback_record_id),
 FOREIGN KEY (run_id, tenant_id) REFERENCES taxonomy_runs(id, tenant_id) ON DELETE CASCADE,
 FOREIGN KEY (feedback_record_id, tenant_id) REFERENCES feedback_records(id, tenant_id) ON DELETE CASCADE
);

CREATE INDEX taxonomy_record_processing_source ON taxonomy_record_processing(feedback_record_id, tenant_id);

CREATE VIEW taxonomy_effective_assignments AS
SELECT a.* FROM taxonomy_topic_assignments a
JOIN feedback_records fr ON fr.id = a.feedback_record_id AND fr.tenant_id = a.tenant_id
WHERE NULLIF(btrim(taxonomy_original_answer_text(fr), U&'\0009\000A\000B\000C\000D\0020' ||
		U&'\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A' ||
		U&'\2028\2029\202F\205F\3000'), '') IS NOT NULL
 AND a.source_hash = encode(sha256(convert_to(taxonomy_original_answer_text(fr), 'UTF8')), 'hex')
UNION ALL
SELECT m.run_id, m.tenant_id, m.feedback_record_id, node.id, 'legacy'::text,
 encode(sha256(convert_to(taxonomy_original_answer_text(fr), 'UTF8')), 'hex'),
 '[]'::jsonb, NULL::bigint, NULL::varchar(255), NULL::bigint, NULL::text, NULL::text, m.created_at
FROM taxonomy_cluster_memberships m
JOIN taxonomy_runs run ON run.id = m.run_id AND run.tenant_id = m.tenant_id AND run.assignments_adopted_at IS NULL
JOIN taxonomy_nodes node ON node.run_id = m.run_id AND node.cluster_id = m.cluster_id AND node.node_type = 'leaf'
JOIN feedback_records fr ON fr.id = m.feedback_record_id AND fr.tenant_id = m.tenant_id
WHERE NULLIF(btrim(taxonomy_original_answer_text(fr), U&'\0009\000A\000B\000C\000D\0020' ||
		U&'\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A' ||
		U&'\2028\2029\202F\205F\3000'), '') IS NOT NULL
 AND NOT EXISTS (SELECT 1 FROM taxonomy_topic_assignments direct
   WHERE direct.run_id = m.run_id AND direct.tenant_id = m.tenant_id
   AND direct.feedback_record_id = m.feedback_record_id AND direct.topic_id = node.id);

-- Up to four visible levels, with current paths and no removed ancestor. Bounded joins retain
-- tenant/record predicate pushdown; every consumer uses these same effective direct links.
CREATE VIEW taxonomy_visible_assignments AS
SELECT a.*, node.id AS direct_topic_id,
 COALESCE(p3.id, p2.id, p1.id, node.id) AS topic_node_id,
 COALESCE(p3.label, p2.label, p1.label, node.label) AS topic_label,
 CASE WHEN node.level = 2 THEN node.id WHEN p1.level = 2 THEN p1.id WHEN p2.level = 2 THEN p2.id END AS subtopic_node_id,
 CASE WHEN node.level = 2 THEN node.label WHEN p1.level = 2 THEN p1.label WHEN p2.level = 2 THEN p2.label END AS subtopic_label,
 COALESCE(cluster.is_outlier, false) AS is_outlier,
 (SELECT jsonb_agg(jsonb_build_object('id', path.id, 'label', path.label, 'level', path.level, 'node_type', path.node_type)
   ORDER BY path.level) FROM (VALUES
     (node.id, node.label, node.level, node.node_type),
     (p1.id, p1.label, p1.level, p1.node_type), (p2.id, p2.label, p2.level, p2.node_type),
     (p3.id, p3.label, p3.level, p3.node_type)) AS path(id, label, level, node_type) WHERE path.id IS NOT NULL) AS path
FROM taxonomy_effective_assignments a
JOIN taxonomy_nodes node ON node.id = a.topic_id AND node.run_id = a.run_id AND node.removed_at IS NULL
LEFT JOIN taxonomy_clusters cluster ON cluster.id = node.cluster_id AND cluster.run_id = node.run_id
LEFT JOIN taxonomy_nodes p1 ON p1.id = node.parent_id AND p1.run_id = node.run_id AND p1.node_type <> 'root' AND p1.removed_at IS NULL
LEFT JOIN taxonomy_nodes p2 ON p2.id = p1.parent_id AND p2.run_id = node.run_id AND p2.node_type <> 'root' AND p2.removed_at IS NULL
LEFT JOIN taxonomy_nodes p3 ON p3.id = p2.parent_id AND p3.run_id = node.run_id AND p3.node_type <> 'root' AND p3.removed_at IS NULL
JOIN taxonomy_nodes root ON root.id = COALESCE(p3.parent_id, p2.parent_id, p1.parent_id, node.parent_id)
 AND root.run_id = node.run_id AND root.node_type = 'root' AND root.removed_at IS NULL;

-- At most one row per record for the established Cube/BI contract. Retain a stored choice, or the
-- previous legacy choice while adoption is pending; otherwise choose by stable topic ID.
CREATE OR REPLACE VIEW taxonomy_current_record_topics AS
SELECT chosen.tenant_id, chosen.feedback_record_id, fr.submission_id, chosen.run_id,
 chosen.topic_node_id, chosen.topic_label, chosen.subtopic_node_id, chosen.subtopic_label,
 chosen.topic_id AS leaf_node_id, chosen.is_outlier
FROM taxonomy_active_runs active
JOIN taxonomy_runs run ON run.id = active.run_id AND run.tenant_id = active.tenant_id
JOIN LATERAL (
 SELECT DISTINCT ON (a.feedback_record_id) a.* FROM taxonomy_visible_assignments a
 LEFT JOIN taxonomy_record_selections selected ON selected.run_id = a.run_id AND selected.tenant_id = a.tenant_id
  AND selected.feedback_record_id = a.feedback_record_id
 WHERE a.run_id = active.run_id AND a.tenant_id = active.tenant_id
 ORDER BY a.feedback_record_id, (a.topic_id = selected.topic_id) DESC NULLS LAST,
   (run.assignments_adopted_at IS NULL AND a.provenance = 'legacy') DESC, a.topic_id
) chosen ON true
JOIN feedback_records fr ON fr.id = chosen.feedback_record_id AND fr.tenant_id = chosen.tenant_id
WHERE active.scope_type = 'directory' AND active.source_type = '' AND active.source_id = '' AND active.field_id = '';

-- +goose Down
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
DROP VIEW taxonomy_visible_assignments;
DROP VIEW taxonomy_effective_assignments;
DROP TABLE taxonomy_record_processing;
DROP TABLE taxonomy_record_selections;
DROP TABLE taxonomy_topic_assignments;
DROP FUNCTION taxonomy_original_answer_text(feedback_records);
ALTER TABLE taxonomy_runs DROP COLUMN assignments_adopted_at;
