package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

var errCurationMutationNotFound = errors.New("curation mutation receipt not found")

func lockActiveCuratedRun(ctx context.Context, transaction tenantWriteTx, tenantID string) (*models.TaxonomyRun, error) {
	run, err := lockActiveDirectoryRun(ctx, transaction, tenantID)
	if err != nil {
		return nil, err
	}

	if err := adoptLegacyTopicExclusions(ctx, transaction, run); err != nil {
		return nil, err
	}

	return run, nil
}

func lockActiveDirectoryRun(ctx context.Context, transaction tenantWriteTx, tenantID string) (*models.TaxonomyRun, error) {
	scope := models.TaxonomyScope{ScopeType: models.TaxonomyScopeTypeDirectory, TenantID: tenantID}
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, taxonomyScopeLockKey(scope)); err != nil {
		return nil, fmt.Errorf("lock curated tree scope: %w", err)
	}

	run, err := queryTaxonomyRun(ctx, transaction, taxonomyRunSelect+`
		FROM taxonomy_runs JOIN taxonomy_active_runs active
		ON active.run_id = taxonomy_runs.id AND active.tenant_id = taxonomy_runs.tenant_id
		WHERE active.tenant_id = $1 AND active.scope_type = 'directory'
		AND active.source_type = '' AND active.source_id = '' AND active.field_id = '' FOR UPDATE OF taxonomy_runs`, tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.NewNotFoundError("taxonomy_tree", "no active topic tree")
	}

	if err != nil {
		return nil, fmt.Errorf("lock live curated tree: %w", err)
	}

	return run, nil
}

func curationRequestHash(request any) (string, error) {
	encoded, err := json.Marshal(request)
	if err != nil {
		return "", fmt.Errorf("encode curated mutation request: %w", err)
	}

	digest := sha256.Sum256(encoded)

	return hex.EncodeToString(digest[:]), nil
}

func replayCurationMutation(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun,
	mutationID uuid.UUID, operation, requestHash string,
) (*models.TaxonomyTopicMutationResponse, error) {
	var (
		previousOperation, previousHash string
		raw                             []byte
	)

	err := transaction.QueryRow(ctx, `SELECT operation, request_hash, response FROM taxonomy_curation_mutations
		WHERE run_id = $1 AND tenant_id = $2 AND mutation_id = $3`, run.ID, run.TenantID, mutationID).
		Scan(&previousOperation, &previousHash, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errCurationMutationNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("read curated mutation receipt: %w", err)
	}

	if operation != previousOperation || requestHash != previousHash {
		return nil, huberrors.NewConflictError("the mutation ID belongs to a different curation request")
	}

	var result models.TaxonomyTopicMutationResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode curated mutation receipt: %w", err)
	}

	return &result, nil
}

func saveCurationMutation(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun,
	mutationID uuid.UUID, operation, requestHash string, result *models.TaxonomyTopicMutationResponse,
) error {
	// The live-tree lock serializes capacity with the edit. A refusal rolls the edit back too.
	var count int
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM (
 SELECT 1 FROM taxonomy_curation_mutations WHERE run_id=$1 AND tenant_id=$2 LIMIT $3
 ) receipts`, run.ID, run.TenantID, models.MaxTaxonomyCurationReceipts).Scan(&count); err != nil {
		return fmt.Errorf("count curated mutation receipts: %w", err)
	}

	if count >= models.MaxTaxonomyCurationReceipts {
		return huberrors.NewValidationError("mutation_id", "the tree's 10000 curation retry receipts are full; existing retries remain available")
	}

	raw, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode curated mutation result: %w", err)
	}

	if len(raw) > models.MaxTaxonomyCurationReceiptBytes {
		return huberrors.NewValidationError("mutation_id", "the curation retry result exceeds the 4 MiB processing limit")
	}

	var storedBytes, resultBytes int64
	if err := transaction.QueryRow(ctx, `SELECT COALESCE(sum(octet_length(response::text)),0),octet_length($3::jsonb::text)
 FROM taxonomy_curation_mutations WHERE run_id=$1 AND tenant_id=$2`, run.ID, run.TenantID, raw).
		Scan(&storedBytes, &resultBytes); err != nil {
		return fmt.Errorf("measure curated mutation receipts: %w", err)
	}

	if resultBytes > models.MaxTaxonomyCurationReceiptBytes || storedBytes+resultBytes > models.MaxTaxonomyCurationInventoryBytes {
		return huberrors.NewValidationError("mutation_id", "the tree's 64 MiB curation retry storage is full; existing retries remain available")
	}

	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_curation_mutations
		(tenant_id, run_id, mutation_id, operation, request_hash, response)
		VALUES ($1, $2, $3, $4, $5, $6)`, run.TenantID, run.ID, mutationID, operation, requestHash, raw); err != nil {
		return fmt.Errorf("save curated mutation receipt: %w", err)
	}

	return nil
}

func requireCurationRevision(run *models.TaxonomyRun, expected int64) error {
	if expected != run.CurationRevision {
		return huberrors.NewConflictError("the topic tree changed; reload its current revision")
	}

	return nil
}

func curatedParent(
	ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, parentID uuid.UUID,
) (*models.TaxonomyNode, error) {
	parent, err := queryTaxonomyNode(ctx, transaction, taxonomyNodeSelect+`
		FROM taxonomy_nodes WHERE id = $1 AND run_id = $2 AND removed_at IS NULL`, parentID, run.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.NewNotFoundError("parent_topic", "parent topic is not visible in the live tree")
	}

	if err != nil {
		return nil, fmt.Errorf("read curated parent: %w", err)
	}

	if parent.NodeType != models.TaxonomyNodeTypeRoot {
		if err := requireLiveTopic(ctx, transaction, parent, run); err != nil {
			return nil, err
		}
	}

	return parent, nil
}

func requireDistinctSiblingLabel(
	ctx context.Context, transaction tenantWriteTx, runID, parentID, excludedID uuid.UUID, label string,
) error {
	rows, err := transaction.Query(ctx, `SELECT label FROM taxonomy_nodes
		WHERE run_id = $1 AND parent_id = $2 AND removed_at IS NULL AND id <> $3 LIMIT $4`,
		runID, parentID, excludedID, models.MaxCuratedTaxonomyTopics+1)
	if err != nil {
		return fmt.Errorf("read sibling topic labels: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var sibling string
		if err := rows.Scan(&sibling); err != nil {
			return fmt.Errorf("scan sibling topic label: %w", err)
		}

		if topicLabelKey(sibling) == topicLabelKey(label) {
			return huberrors.NewConflictError("a topic with this label already exists under the selected parent")
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate sibling topic labels: %w", err)
	}

	return nil
}

// AddTopic atomically inserts the empty node, advances the tree revision and stores the retry receipt.
func (r *TaxonomyRepository) AddTopic(
	ctx context.Context, req models.AddTaxonomyTopicRequest,
) (*models.TaxonomyTopicMutationResponse, error) {
	requestHash, err := curationRequestHash(req)
	if err != nil {
		return nil, err
	}

	var result *models.TaxonomyTopicMutationResponse

	err = withTenantWritePoolTx(ctx, r.db, []string{req.TenantID}, func(transaction tenantWriteTx) error {
		run, err := lockActiveCuratedRun(ctx, transaction, req.TenantID)
		if err != nil {
			return err
		}

		result, err = replayCurationMutation(ctx, transaction, run, req.MutationID, "add", requestHash)
		if err == nil {
			return nil
		}

		if !errors.Is(err, errCurationMutationNotFound) {
			return err
		}

		if err := requireCurationRevision(run, req.ExpectedRevision); err != nil {
			return err
		}

		parent, err := curatedParent(ctx, transaction, run, req.ParentID)
		if err != nil {
			return err
		}

		if parent.Level >= models.MaxCuratedTaxonomyLevels {
			return huberrors.NewValidationError("parent_id", "topics support at most four visible levels")
		}

		if err := requireUnexcludedTopicLabel(ctx, transaction, run, req.Label); err != nil {
			return err
		}

		var count int
		if err := transaction.QueryRow(ctx, `SELECT count(*) FROM taxonomy_nodes
			WHERE run_id = $1 AND removed_at IS NULL AND node_type <> 'root'`, run.ID).Scan(&count); err != nil {
			return fmt.Errorf("count curated topics: %w", err)
		}

		if count >= models.MaxCuratedTaxonomyTopics {
			return huberrors.NewValidationError("parent_id", "a curated tree supports at most 10000 visible topics")
		}

		if err := requireDistinctSiblingLabel(ctx, transaction, run.ID, parent.ID, uuid.Nil, req.Label); err != nil {
			return err
		}

		if err := ensureSiblingAppendCapacity(ctx, transaction, run.ID, parent.ID, 1); err != nil {
			return err
		}

		if err := promoteCuratedDestination(ctx, transaction, run, parent); err != nil {
			return err
		}

		node, err := queryTaxonomyNode(ctx, transaction, `WITH taxonomy_nodes AS (
			INSERT INTO taxonomy_nodes (run_id, parent_id, node_type, label, original_label, level, sort_order)
			SELECT $1, $2, 'branch', $3, $3, $4, COALESCE(MAX(sort_order), -1) + 1
			FROM taxonomy_nodes WHERE run_id = $1 AND parent_id = $2 RETURNING *
		)`+taxonomyNodeSelect+` FROM taxonomy_nodes`, run.ID, parent.ID, req.Label, parent.Level+1)
		if err != nil {
			return fmt.Errorf("insert empty curated topic: %w", err)
		}

		if err := requireCuratedVocabularyCapacity(ctx, transaction, run); err != nil {
			return err
		}

		revision, err := bumpCurationRevision(ctx, transaction, run)
		if err != nil {
			return err
		}

		if err := insertNodeEvent(ctx, transaction, run, node.ID, "add", req.ActorID, nil,
			map[string]any{"label": node.Label, "parent_id": parent.ID}); err != nil {
			return err
		}

		result = &models.TaxonomyTopicMutationResponse{Node: node, Revision: revision}

		return saveCurationMutation(ctx, transaction, run, req.MutationID, "add", requestHash, result)
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// Adding a child promotes only its destination; direct assignments and node identity survive.
func promoteCuratedDestination(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun, parent *models.TaxonomyNode) error {
	if parent.NodeType != models.TaxonomyNodeTypeLeaf {
		return nil
	}

	_, err := transaction.Exec(ctx, `UPDATE taxonomy_nodes SET node_type='branch',updated_at=NOW()
 WHERE run_id=$1
 AND id=$2`,
		run.ID, parent.ID)
	if err != nil {
		return fmt.Errorf("promote curated destination: %w", err)
	}

	return nil
}
