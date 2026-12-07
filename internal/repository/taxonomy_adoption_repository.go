package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// Called only while holding the tenant, scope and run locks. Genuine legacy removals include their
// still-stored descendants; merged sources alone do not reject meaning and must not create exclusions.
func adoptLegacyTopicExclusions(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun) error {
	var adopted bool
	if err := transaction.QueryRow(ctx, `SELECT exclusions_adopted_at IS NOT NULL FROM taxonomy_runs
		WHERE id=$1 AND tenant_id=$2`, run.ID, run.TenantID).Scan(&adopted); err != nil {
		return fmt.Errorf("read topic history adoption: %w", err)
	}

	if adopted {
		return nil
	}

	roots, err := readLegacyRemovedTopicIDs(ctx, transaction, run)
	if err != nil {
		return err
	}

	if len(roots) > 0 {
		if err := persistTopicExclusions(ctx, transaction, run, roots...); err != nil {
			return err
		}

		if err := retireAdoptedTopicDescendants(ctx, transaction, run, roots); err != nil {
			return err
		}
	}

	return markTopicExclusionsAdopted(ctx, transaction, run)
}

func retireAdoptedTopicDescendants(
	ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, roots []uuid.UUID,
) error {
	// These descendants were already invisible. Record their retirement now without inventing
	// a historical actor; the original parent removal events remain the audit record.
	if _, err := transaction.Exec(ctx, `WITH RECURSIVE removed_subtree AS (`+removedTopicSubtreeSQL+`
	), invalidated_processing AS (
		UPDATE taxonomy_record_processing processing SET state='pending',reason=NULL,updated_at=NOW()
		WHERE processing.run_id=$1 AND processing.tenant_id=$3 AND processing.state='completed' AND EXISTS (
			SELECT 1 FROM taxonomy_effective_assignments assignment JOIN removed_subtree topic ON topic.id=assignment.topic_id
			WHERE assignment.run_id=$1 AND assignment.tenant_id=$3
			AND assignment.feedback_record_id=processing.feedback_record_id AND assignment.source_hash=processing.source_hash
		)
	) UPDATE taxonomy_nodes SET removed_at=NOW(),updated_at=NOW()
	WHERE run_id=$1 AND removed_at IS NULL AND id IN (SELECT id FROM removed_subtree)`, run.ID, roots, run.TenantID); err != nil {
		return fmt.Errorf("retire adopted topic descendants: %w", err)
	}

	return nil
}

func readLegacyRemovedTopicIDs(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun) ([]uuid.UUID, error) {
	rows, err := transaction.Query(ctx, `SELECT node.id FROM taxonomy_nodes node
		WHERE node.run_id=$1 AND node.removed_at IS NOT NULL AND node.node_type<>'root' AND EXISTS (
			SELECT 1 FROM taxonomy_node_events event WHERE event.run_id=$1 AND event.tenant_id=$2
			AND event.node_id=node.id AND event.event_type='soft_remove'
		) ORDER BY node.id LIMIT $3`, run.ID, run.TenantID, models.MaxTaxonomyExclusionTerms+1)
	if err != nil {
		return nil, fmt.Errorf("read legacy topic removals: %w", err)
	}
	defer rows.Close()

	roots := make([]uuid.UUID, 0)

	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan legacy topic removal: %w", err)
		}

		if len(roots) >= models.MaxTaxonomyExclusionTerms {
			return nil, huberrors.NewValidationError("topic_id", "legacy topic history exceeds the supported processing limit")
		}

		roots = append(roots, id)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate legacy topic removals: %w", err)
	}

	return roots, nil
}

func markTopicExclusionsAdopted(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun) error {
	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_runs SET exclusions_adopted_at=NOW()
		WHERE id=$1 AND tenant_id=$2`, run.ID, run.TenantID); err != nil {
		return fmt.Errorf("finish topic history adoption: %w", err)
	}

	return nil
}
