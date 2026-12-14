package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// RemoveTopic commits subtree retirement and the retry receipt under the dataset publication lock.
func (r *TaxonomyRepository) RemoveTopic(
	ctx context.Context, topicID uuid.UUID, req models.RemoveTaxonomyTopicRequest,
) (*models.TaxonomyTopicMutationResponse, error) {
	requestHash, err := curationRequestHash(struct {
		TopicID uuid.UUID                         `json:"topic_id"`
		Request models.RemoveTaxonomyTopicRequest `json:"request"`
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

		result, err = replayCurationMutation(ctx, transaction, run, req.MutationID, "remove", requestHash)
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

		result, err = retireTopicSubtree(ctx, transaction, run, node, req.ActorID)
		if err != nil {
			return err
		}

		return saveCurationMutation(ctx, transaction, run, req.MutationID, "remove", requestHash, result)
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func retireTopicSubtree(
	ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, node *models.TaxonomyNode, actorID string,
) (*models.TaxonomyTopicMutationResponse, error) {
	if node.NodeType == models.TaxonomyNodeTypeRoot {
		return nil, huberrors.NewValidationError("topic_id", "the invisible tree root cannot be removed")
	}

	if err := persistTopicExclusions(ctx, transaction, run, node.ID); err != nil {
		return nil, err
	}

	if err := invalidateRemovedTopicProcessing(ctx, transaction, run, node.ID); err != nil {
		return nil, err
	}

	updated, err := queryTaxonomyNode(ctx, transaction, `WITH RECURSIVE removed_subtree AS (`+removedTopicSubtreeSQL+`
	), updated_nodes AS (
		UPDATE taxonomy_nodes SET removed_at=NOW(),removed_by=$3,updated_at=NOW()
		WHERE run_id=$1 AND removed_at IS NULL AND id IN (SELECT id FROM removed_subtree) RETURNING *
	)`+taxonomyNodeSelect+` FROM updated_nodes WHERE id=$4`, run.ID, []uuid.UUID{node.ID}, actorID, node.ID)
	if err != nil {
		return nil, fmt.Errorf("retire topic subtree: %w", err)
	}

	if err := requireCuratedVocabularyCapacity(ctx, transaction, run); err != nil {
		return nil, err
	}

	revision, err := bumpCurationRevision(ctx, transaction, run)
	if err != nil {
		return nil, err
	}

	if err := insertNodeEvent(ctx, transaction, run, node.ID, "soft_remove", actorID,
		map[string]any{"label": node.Label, "removed_at": nil}, map[string]string{"removed_by": actorID}); err != nil {
		return nil, err
	}

	if err := markTopicExclusionsAdopted(ctx, transaction, run); err != nil {
		return nil, err
	}

	return &models.TaxonomyTopicMutationResponse{Node: updated, Revision: revision}, nil
}
