package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// GetFeedbackRecordTopicAssignments reads pointer, assignments, current paths and processing in one MVCC snapshot.
func (r *TaxonomyRepository) GetFeedbackRecordTopicAssignments(
	ctx context.Context, recordID uuid.UUID, tenantID string,
) (*models.FeedbackRecordTopicAssignmentsResponse, error) {
	result := &models.FeedbackRecordTopicAssignmentsResponse{Assignments: []models.TaxonomyTopicAssignment{}}

	var raw []byte

	err := r.db.QueryRow(ctx, `WITH owned_record AS (
  SELECT fr.id, fr.tenant_id, `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL AS eligible,
   encode(sha256(convert_to(`+taxonomyOriginalAnswerTextSQL+`, 'UTF8')), 'hex') AS source_hash
  FROM feedback_records fr WHERE fr.id = $1 AND fr.tenant_id = $2
 ), active_run AS (
  SELECT run.id, run.curation_revision FROM taxonomy_active_runs active
  JOIN taxonomy_runs run ON run.id = active.run_id AND run.tenant_id = active.tenant_id
  WHERE active.tenant_id = $2 AND active.scope_type = 'directory'
   AND active.source_type = '' AND active.source_id = '' AND active.field_id = ''
 ), assignments AS (
  SELECT COALESCE(jsonb_agg(jsonb_build_object(
   'topic_id', a.topic_id, 'path', a.path, 'provenance', a.provenance, 'evidence', a.evidence,
   'source_hash', a.source_hash, 'matched_tree_revision', a.matched_tree_revision,
   'graph_id', a.graph_id, 'context_revision', a.context_revision, 'provider', a.provider, 'model', a.model
  ) ORDER BY a.topic_id), '[]'::jsonb) AS data
  FROM taxonomy_visible_assignments a JOIN active_run run ON run.id = a.run_id
  WHERE a.tenant_id = $2 AND a.feedback_record_id = $1
 ), snapshot AS (
  SELECT run.id, run.curation_revision, fr.eligible, assignments.data,
   CASE WHEN run.id IS NULL THEN NULL WHEN NOT fr.eligible THEN 'excluded'
    ELSE COALESCE(processing.state, CASE WHEN jsonb_array_length(assignments.data) > 0 THEN 'completed' ELSE 'pending' END) END AS state,
   CASE WHEN run.id IS NOT NULL AND NOT fr.eligible THEN 'ineligible_original_answer'
    ELSE processing.reason END AS reason
  FROM owned_record fr LEFT JOIN active_run run ON true CROSS JOIN assignments
  LEFT JOIN taxonomy_record_processing processing ON processing.run_id = run.id AND processing.tenant_id = fr.tenant_id
   AND processing.feedback_record_id = fr.id AND processing.source_hash = fr.source_hash
 ) SELECT CASE WHEN id IS NULL THEN 'no_active_taxonomy' WHEN NOT eligible THEN 'excluded'
   WHEN jsonb_array_length(data) > 0 THEN 'classified' WHEN state = 'completed' THEN 'unmatched' ELSE state END,
  id, curation_revision, state, reason, data FROM snapshot`, recordID, tenantID).
		Scan(&result.Status, &result.RunID, &result.TreeRevision, &result.ProcessingState, &result.Reason, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.NewNotFoundError("feedback_record", "feedback record not found")
	}

	if err != nil {
		return nil, fmt.Errorf("read plural topic assignments: %w", err)
	}

	if err := json.Unmarshal(raw, &result.Assignments); err != nil {
		return nil, fmt.Errorf("decode plural topic assignments: %w", err)
	}

	return result, nil
}

// A removed match requires another classification; it cannot become a successful no-match result.
// Include stored hashes hidden by a source correction, under the same dataset publication lock.
func invalidateRemovedTopicProcessing(
	ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, nodeIDs ...uuid.UUID,
) error {
	_, err := transaction.Exec(ctx, `WITH RECURSIVE removed_subtree AS (`+removedTopicSubtreeSQL+`
	) UPDATE taxonomy_record_processing processing SET state='pending',reason=NULL,updated_at=NOW()
	WHERE processing.run_id=$1 AND processing.tenant_id=$3 AND processing.state='completed'
	AND (EXISTS (
		SELECT 1 FROM taxonomy_topic_assignments assignment JOIN removed_subtree topic ON topic.id=assignment.topic_id
		WHERE assignment.run_id=$1 AND assignment.tenant_id=$3
		AND assignment.feedback_record_id=processing.feedback_record_id AND assignment.source_hash=processing.source_hash
	) OR EXISTS (
  SELECT 1 FROM taxonomy_cluster_memberships membership
  JOIN taxonomy_nodes node ON node.run_id=membership.run_id AND node.cluster_id=membership.cluster_id
  JOIN removed_subtree topic ON topic.id=node.id
  JOIN taxonomy_runs run ON run.id=membership.run_id AND run.tenant_id=membership.tenant_id
  WHERE membership.run_id=$1 AND membership.tenant_id=$3
   AND membership.feedback_record_id=processing.feedback_record_id AND run.assignments_adopted_at IS NULL
 ))`, run.ID, nodeIDs, run.TenantID)
	if err != nil {
		return fmt.Errorf("invalidate removed topic processing: %w", err)
	}

	return nil
}
