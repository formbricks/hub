package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// MoveTopic serializes with publication and other edits, preserving every node and membership ID.
func (r *TaxonomyRepository) MoveTopic(
	ctx context.Context, topicID uuid.UUID, req models.MoveTaxonomyTopicRequest,
) (*models.TaxonomyTopicMutationResponse, error) {
	requestHash, err := curationRequestHash(struct {
		TopicID uuid.UUID                       `json:"topic_id"`
		Request models.MoveTaxonomyTopicRequest `json:"request"`
	}{topicID, req})
	if err != nil {
		return nil, err
	}

	var result *models.TaxonomyTopicMutationResponse

	err = withTenantWritePoolTx(ctx, r.db, []string{req.TenantID}, func(transaction tenantWriteTx) error {
		run, err := lockActiveCuratedRun(ctx, transaction, req.TenantID)
		if err != nil {
			return err
		}

		result, err = replayCurationMutation(ctx, transaction, run, req.MutationID, "move", requestHash)
		if err == nil {
			return nil
		}

		if !errors.Is(err, errCurationMutationNotFound) {
			return err
		}

		if err := requireCurationRevision(run, req.ExpectedRevision); err != nil {
			return err
		}

		node, err := curatedParent(ctx, transaction, run, topicID)
		if err != nil {
			return err
		}

		if node.NodeType == models.TaxonomyNodeTypeRoot {
			return huberrors.NewValidationError("topic_id", "the invisible tree root cannot be moved")
		}

		parent, err := curatedParent(ctx, transaction, run, req.ParentID)
		if err != nil {
			return err
		}

		result = &models.TaxonomyTopicMutationResponse{Node: node, Revision: run.CurationRevision}
		if node.ParentID != nil && *node.ParentID == parent.ID {
			return saveCurationMutation(ctx, transaction, run, req.MutationID, "move", requestHash, result)
		}

		var (
			cycle  bool
			height int
		)
		if err := transaction.QueryRow(ctx, `WITH RECURSIVE subtree AS (
			SELECT id, level FROM taxonomy_nodes WHERE id = $1 AND run_id = $2 AND removed_at IS NULL
			UNION ALL
			SELECT child.id, child.level FROM taxonomy_nodes child JOIN subtree ancestor ON child.parent_id = ancestor.id
			WHERE child.run_id = $2 AND child.removed_at IS NULL
		) SELECT bool_or(id = $3), max(level) - $4 FROM subtree`, node.ID, run.ID, parent.ID, node.Level).Scan(&cycle, &height); err != nil {
			return fmt.Errorf("inspect moved topic subtree: %w", err)
		}

		if cycle {
			return huberrors.NewValidationError("parent_id", "a topic cannot move into its own subtree")
		}

		if parent.Level+1+height > models.MaxCuratedTaxonomyLevels {
			return huberrors.NewValidationError("parent_id", "the whole subtree must fit within four visible levels")
		}

		if err := requireDistinctSiblingLabel(ctx, transaction, run.ID, parent.ID, node.ID, node.Label); err != nil {
			return err
		}

		if err := ensureSiblingAppendCapacity(ctx, transaction, run.ID, parent.ID, 1); err != nil {
			return err
		}

		if err := promoteCuratedDestination(ctx, transaction, run, parent); err != nil {
			return err
		}

		if _, err := transaction.Exec(ctx, `WITH RECURSIVE subtree AS (
			SELECT id FROM taxonomy_nodes WHERE id = $1 AND run_id = $2 AND removed_at IS NULL
			UNION ALL
			SELECT child.id FROM taxonomy_nodes child JOIN subtree ancestor ON child.parent_id = ancestor.id
			WHERE child.run_id = $2 AND child.removed_at IS NULL
		) UPDATE taxonomy_nodes SET level = level + $3, updated_at = NOW()
		WHERE run_id = $2 AND id IN (SELECT id FROM subtree)`, node.ID, run.ID, parent.Level+1-node.Level); err != nil {
			return fmt.Errorf("move curated subtree levels: %w", err)
		}

		updated, err := queryTaxonomyNode(ctx, transaction, `WITH taxonomy_nodes AS (
			UPDATE taxonomy_nodes SET parent_id = $3, sort_order = (
				SELECT COALESCE(MAX(sibling.sort_order), -1) + 1 FROM taxonomy_nodes sibling
				WHERE sibling.run_id = $2 AND sibling.parent_id = $3
			), updated_at = NOW() WHERE id = $1 AND run_id = $2 RETURNING *
		)`+taxonomyNodeSelect+` FROM taxonomy_nodes`, node.ID, run.ID, parent.ID)
		if err != nil {
			return fmt.Errorf("move curated topic parent: %w", err)
		}

		revision, err := bumpCurationRevision(ctx, transaction, run)
		if err != nil {
			return err
		}

		if err := insertNodeEvent(ctx, transaction, run, node.ID, "move", req.ActorID,
			map[string]any{"parent_id": node.ParentID, "level": node.Level},
			map[string]any{"parent_id": parent.ID, "level": updated.Level}); err != nil {
			return err
		}

		result = &models.TaxonomyTopicMutationResponse{Node: updated, Revision: revision}

		return saveCurationMutation(ctx, transaction, run, req.MutationID, "move", requestHash, result)
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}
