package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// GetDraftReview resolves a private tree only through its tenant-owned draft identity.
func (r *TaxonomyJobsRepository) GetDraftReview(ctx context.Context, tenantID string,
	draftID uuid.UUID,
) (*models.TaxonomyDraftReview, error) {
	transaction, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin draft review snapshot: %w", err)
	}
	defer rollbackQuietly(ctx, transaction, "draft review rollback failed")

	draft, err := scanTaxonomyDraft(transaction.QueryRow(ctx, taxonomyDraftSelect+` WHERE tenant_id=$1 AND id=$2`, tenantID, draftID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.NewNotFoundError("taxonomy_draft", "taxonomy draft not found")
	}

	if err != nil {
		return nil, fmt.Errorf("read private draft metadata: %w", err)
	}

	return readDraftReview(ctx, transaction, draft)
}

func readDraftReview(ctx context.Context, transaction pgx.Tx, draft *models.TaxonomyDraft) (*models.TaxonomyDraftReview, error) {
	tenantID := draft.TenantID

	job, err := scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND id=$2 AND run_id=$3`,
		tenantID, draft.JobID, draft.RunID))
	if err != nil {
		return nil, fmt.Errorf("read private draft progress: %w", err)
	}

	review := &models.TaxonomyDraftReview{Draft: draft, Job: job}
	if draft.State != "ready" && draft.State != "applying" && draft.State != "applied" {
		return review, nil
	}

	current := true
	if draft.State != "applied" {
		current, err = draftReviewCurrent(ctx, transaction, draft)
	}

	if err != nil {
		return nil, err
	}

	if !current {
		review.RequiresRebuild = true

		return review, nil
	}

	run, err := queryTaxonomyRun(ctx, transaction, taxonomyRunSelect+` FROM taxonomy_runs WHERE tenant_id=$1 AND id=$2`, tenantID, draft.RunID)
	if err != nil {
		return nil, fmt.Errorf("read private draft run: %w", err)
	}

	nodes, err := listVisibleTaxonomyNodes(ctx, transaction, run.ID)
	if err != nil {
		return nil, err
	}

	review.Tree = &models.TaxonomyDraftTree{Run: *run, Root: buildTaxonomyTree(nodes), Revision: run.CurationRevision}

	return review, nil
}

// Only successfully applied context and the reviewed live tree invalidate a ready draft.
// Incoming originals are deliberately absent; Apply catches them up to a fresh cutoff.
func draftReviewCurrent(ctx context.Context, reader queryer, draft *models.TaxonomyDraft) (bool, error) {
	var current bool

	err := reader.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_drafts draft
  JOIN taxonomy_runs base ON base.id=draft.base_run_id AND base.tenant_id=draft.tenant_id
  JOIN taxonomy_active_runs active ON active.run_id=base.id AND active.tenant_id=base.tenant_id
  JOIN taxonomy_classification_jobs generation ON generation.id=draft.generation_job_id AND generation.tenant_id=draft.tenant_id
  WHERE draft.tenant_id=$1 AND draft.id=$2 AND draft.state IN ('ready','applying')
  AND active.scope_type='directory' AND active.source_type='' AND active.source_id='' AND active.field_id=''
  AND base.curation_revision=draft.base_revision AND taxonomy_classification_tree_hash(base.id)=draft.base_hash
  AND generation.state='completed'
  AND COALESCE((SELECT configuration_revision FROM taxonomy_applied_contexts WHERE tenant_id=$1),0)=generation.configuration_revision
  AND NOT EXISTS(SELECT 1 FROM taxonomy_discovery_candidates WHERE tenant_id=$1 AND job_id=generation.id AND discarded)
  AND NOT EXISTS(SELECT 1 FROM taxonomy_classification_inputs input
   JOIN feedback_records original ON original.id=input.feedback_record_id AND original.tenant_id=input.tenant_id
   WHERE input.tenant_id=$1 AND input.job_id=generation.id
   AND (taxonomy_original_answer_text(original) IS NULL OR taxonomy_classification_input_hash(original)<>input.input_hash)))`,
		draft.TenantID, draft.ID).Scan(&current)
	if err != nil {
		return false, fmt.Errorf("check ready draft freshness: %w", err)
	}

	return current, nil
}

// GetCurrentDraftReview recovers the latest undecided draft on the current live tree.
func (r *TaxonomyJobsRepository) GetCurrentDraftReview(ctx context.Context, tenantID string) (*models.TaxonomyDraftReview, error) {
	transaction, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin current draft review snapshot: %w", err)
	}
	defer rollbackQuietly(ctx, transaction, "current draft review rollback failed")

	draft, err := scanTaxonomyDraft(transaction.QueryRow(ctx, taxonomyDraftSelect+`
 WHERE tenant_id=$1 AND state NOT IN ('applied','discarded') AND base_run_id=(
  SELECT run_id FROM taxonomy_active_runs WHERE tenant_id=$1 AND scope_type='directory'
   AND source_type='' AND source_id='' AND field_id='')
 ORDER BY created_at DESC,id DESC LIMIT 1`, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.NewNotFoundError("taxonomy_draft", "taxonomy draft not found")
	}

	if err != nil {
		return nil, fmt.Errorf("read current private draft metadata: %w", err)
	}

	return readDraftReview(ctx, transaction, draft)
}
