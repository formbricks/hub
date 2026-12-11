-- +goose NO TRANSACTION
-- +goose Up
-- Classification is available before the first complete business-context delivery. Revision zero
-- with no graph is honest provenance, distinct from a positive revision of an identified graph.
-- Release the short DDL lock before scanning historical assignments during validation.
SET lock_timeout = '1s';
ALTER TABLE taxonomy_topic_assignments
 DROP CONSTRAINT IF EXISTS taxonomy_topic_assignments_provenance_fields,
 ADD CONSTRAINT taxonomy_topic_assignments_provenance_fields CHECK ((provenance = 'legacy' AND evidence = '[]'::jsonb AND matched_tree_revision IS NULL
 AND graph_id IS NULL AND context_revision IS NULL AND provider IS NULL AND model IS NULL)
 OR (provenance = 'verified' AND jsonb_array_length(evidence) > 0 AND matched_tree_revision IS NOT NULL AND matched_tree_revision > 0
 AND context_revision IS NOT NULL AND context_revision >= 0
 AND ((graph_id IS NULL AND context_revision = 0) OR (graph_id IS NOT NULL AND btrim(graph_id) <> ''))
 AND provider IS NOT NULL AND btrim(provider) <> '' AND model IS NOT NULL AND btrim(model) <> '')) NOT VALID;
ALTER TABLE taxonomy_topic_assignments VALIDATE CONSTRAINT taxonomy_topic_assignments_provenance_fields;
RESET lock_timeout;

-- +goose Down
-- A rollback refuses rows the old release cannot represent; it never invents a graph identity or
-- deletes verified evidence. DROP + ADD is one atomic statement if that stricter validation fails.
SET lock_timeout = '1s';
ALTER TABLE taxonomy_topic_assignments
 DROP CONSTRAINT IF EXISTS taxonomy_topic_assignments_provenance_fields,
 ADD CONSTRAINT taxonomy_topic_assignments_provenance_fields CHECK ((provenance = 'legacy' AND evidence = '[]'::jsonb AND matched_tree_revision IS NULL
 AND graph_id IS NULL AND context_revision IS NULL AND provider IS NULL AND model IS NULL)
 OR (provenance = 'verified' AND jsonb_array_length(evidence) > 0 AND matched_tree_revision IS NOT NULL AND matched_tree_revision > 0
 AND graph_id IS NOT NULL AND btrim(graph_id) <> '' AND context_revision IS NOT NULL AND context_revision >= 0
 AND provider IS NOT NULL AND btrim(provider) <> '' AND model IS NOT NULL AND btrim(model) <> ''));
RESET lock_timeout;
