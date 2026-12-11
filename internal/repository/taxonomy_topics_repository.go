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

// GetTopics reads the active pointer, revision and labels in a single MVCC statement snapshot.
func (r *TaxonomyRepository) GetTopics(ctx context.Context, tenantID string) (*models.TaxonomyTopicsResponse, error) {
	var (
		runID    uuid.UUID
		revision int64
		raw      []byte
	)

	err := r.db.QueryRow(ctx, `SELECT run.id, run.curation_revision, COALESCE((
		SELECT jsonb_agg(to_jsonb(node) ORDER BY node.level, node.sort_order, node.id)
		FROM taxonomy_nodes node WHERE node.run_id = run.id AND node.removed_at IS NULL
	), '[]'::jsonb)
	FROM taxonomy_active_runs active JOIN taxonomy_runs run ON run.id = active.run_id AND run.tenant_id = active.tenant_id
	WHERE active.tenant_id = $1 AND active.scope_type = 'directory'
	  AND active.source_type = '' AND active.source_id = '' AND active.field_id = ''`, tenantID).Scan(&runID, &revision, &raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, huberrors.NewNotFoundError("taxonomy_tree", "no active topic tree")
		}

		return nil, fmt.Errorf("read curated topic snapshot: %w", err)
	}

	var nodes []models.TaxonomyNode
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return nil, fmt.Errorf("decode curated topics: %w", err)
	}

	root := buildTaxonomyTree(nodes)
	if root == nil {
		return nil, huberrors.NewNotFoundError("taxonomy_tree", "no active topic tree")
	}

	return &models.TaxonomyTopicsResponse{TreeID: root.ID, RunID: runID, Revision: revision, Root: root}, nil
}

type topicRename struct {
	tenantID, actorID, label string
	// The released legacy adapter has no compare-and-set or retry receipt.
}

// RenameTopic stores an actor- and target-bound retry receipt under the live-tree lock.
func (r *TaxonomyRepository) RenameTopic(
	ctx context.Context, nodeID uuid.UUID, req models.RenameTaxonomyTopicRequest,
) (*models.TaxonomyTopicMutationResponse, error) {
	requestHash, err := curationRequestHash(struct {
		TopicID uuid.UUID                         `json:"topic_id"`
		Request models.RenameTaxonomyTopicRequest `json:"request"`
	}{nodeID, req})
	if err != nil {
		return nil, err
	}

	var result *models.TaxonomyTopicMutationResponse

	err = withTenantWritePoolTx(ctx, r.db, []string{req.TenantID}, func(transaction tenantWriteTx) error {
		run, err := lockActiveCuratedRun(ctx, transaction, req.TenantID)
		if err != nil {
			return err
		}

		result, err = replayCurationMutation(ctx, transaction, run, req.MutationID, "rename", requestHash)
		if err == nil {
			return nil
		}

		if !errors.Is(err, errCurationMutationNotFound) {
			return err
		}

		node, err := curatedParent(ctx, transaction, run, nodeID)
		if err != nil {
			return err
		}

		if err := requireLiveTopic(ctx, transaction, node, run); err != nil {
			return err
		}

		if err := requireCurationRevision(run, req.ExpectedRevision); err != nil {
			return err
		}

		result = &models.TaxonomyTopicMutationResponse{Node: node, Revision: run.CurationRevision}
		if node.Label == req.Label {
			return saveCurationMutation(ctx, transaction, run, req.MutationID, "rename", requestHash, result)
		}

		if err := requireUnexcludedTopicLabel(ctx, transaction, run, req.Label); err != nil {
			return err
		}

		if node.ParentID != nil {
			if err := requireDistinctSiblingLabel(ctx, transaction, run.ID, *node.ParentID, node.ID, req.Label); err != nil {
				return err
			}
		}

		result, err = renameTaxonomyNodeLabel(ctx, transaction, run, node, req.Label, req.ActorID)
		if err != nil {
			return err
		}

		return saveCurationMutation(ctx, transaction, run, req.MutationID, "rename", requestHash, result)
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (r *TaxonomyRepository) renameTopic(
	ctx context.Context, nodeID uuid.UUID, command topicRename,
) (*models.TaxonomyTopicMutationResponse, error) {
	var result *models.TaxonomyTopicMutationResponse

	err := withTenantWritePoolTx(ctx, r.db, []string{command.tenantID}, func(transaction tenantWriteTx) error {
		node, run, err := getNodeForUpdate(ctx, transaction, nodeID, command.tenantID)
		if err != nil {
			return err
		}

		if run.ScopeType == models.TaxonomyScopeTypeDirectory {
			if err := requireLiveTopic(ctx, transaction, node, run); err != nil {
				return err
			}
		}

		result = &models.TaxonomyTopicMutationResponse{Node: node, Revision: run.CurationRevision}
		if node.Label == command.label {
			return nil
		}

		if err := requireUnexcludedTopicLabel(ctx, transaction, run, command.label); err != nil {
			return err
		}

		if run.ScopeType == models.TaxonomyScopeTypeDirectory && node.ParentID != nil {
			if err := requireDistinctSiblingLabel(ctx, transaction, run.ID, *node.ParentID, node.ID, command.label); err != nil {
				return err
			}
		}

		result, err = renameTaxonomyNodeLabel(ctx, transaction, run, node, command.label, command.actorID)

		return err
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func renameTaxonomyNodeLabel(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun,
	node *models.TaxonomyNode, label, actorID string,
) (*models.TaxonomyTopicMutationResponse, error) {
	updated, err := queryTaxonomyNode(ctx, transaction, `WITH taxonomy_nodes AS (
			UPDATE taxonomy_nodes SET label = $2, matching_synonyms = '{}', updated_at = NOW()
			WHERE id = $1 AND run_id = $3 RETURNING *
		)`+taxonomyNodeSelect+` FROM taxonomy_nodes`, node.ID, label, run.ID)
	if err != nil {
		return nil, fmt.Errorf("rename curated topic: %w", err)
	}

	if err := requireCuratedVocabularyCapacity(ctx, transaction, run); err != nil {
		return nil, err
	}

	revision, err := bumpCurationRevision(ctx, transaction, run)
	if err != nil {
		return nil, err
	}

	if err := insertNodeEvent(ctx, transaction, run, node.ID, "rename", actorID,
		map[string]any{"label": node.Label, "matching_synonyms": node.MatchingSynonyms}, map[string]string{"label": label}); err != nil {
		return nil, err
	}

	return &models.TaxonomyTopicMutationResponse{Node: updated, Revision: revision}, nil
}

func bumpCurationRevision(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun) (int64, error) {
	var revision int64

	err := transaction.QueryRow(ctx, `UPDATE taxonomy_runs SET curation_revision = curation_revision + 1
		WHERE id = $1 AND tenant_id = $2 RETURNING curation_revision`, run.ID, run.TenantID).Scan(&revision)
	if err != nil {
		return 0, fmt.Errorf("advance taxonomy curation revision: %w", err)
	}

	return revision, nil
}

// A hidden descendant or an old generation cannot be edited by guessing its topic ID.
func requireLiveTopic(ctx context.Context, transaction tenantWriteTx, node *models.TaxonomyNode, run *models.TaxonomyRun) error {
	if node.NodeType == models.TaxonomyNodeTypeRoot || run.ScopeType != models.TaxonomyScopeTypeDirectory {
		return huberrors.NewValidationError("topic_id", "only a non-root topic in the live dataset tree can be edited")
	}

	var visible bool

	err := transaction.QueryRow(ctx, `WITH RECURSIVE lineage AS (
		SELECT id, parent_id, node_type, 0 AS depth FROM taxonomy_nodes WHERE id = $1 AND run_id = $2 AND removed_at IS NULL
		UNION ALL
		SELECT parent.id, parent.parent_id, parent.node_type, child.depth + 1
		FROM lineage child JOIN taxonomy_nodes parent ON parent.id = child.parent_id AND parent.run_id = $2
		WHERE parent.removed_at IS NULL AND child.depth < 4
	)
	SELECT EXISTS (SELECT 1 FROM lineage WHERE node_type = 'root')
	AND EXISTS (SELECT 1 FROM taxonomy_active_runs WHERE run_id = $2 AND tenant_id = $3 AND scope_type = 'directory')`,
		node.ID, run.ID, run.TenantID).Scan(&visible)
	if err != nil {
		return fmt.Errorf("check live topic visibility: %w", err)
	}

	if !visible {
		return huberrors.NewNotFoundError("taxonomy_topic", "topic is not visible in the live tree")
	}

	return nil
}
