package repository

import (
	"context"
	"fmt"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/jsonutil"
	"github.com/formbricks/hub/internal/models"
)

// Initial generation exposes run progress. Start over has a separate administrator-only draft read.
const taxonomyPublicRunPredicate = `(COALESCE(taxonomy_runs.params->>'generation_mode','')<>'draft'
 OR taxonomy_runs.params ? 'generation_published_at')`

func lockDraftGenerationRun(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob) (*models.TaxonomyRun, error) {
	// Lock the live base before the target, including against legacy edits that lock that run.
	if _, err := lockActiveDirectoryRun(ctx, transaction, job.TenantID); err != nil {
		return nil, err
	}

	run, err := lockInitialGenerationRun(ctx, transaction, job)
	if err != nil {
		return nil, err
	}

	if _, err := scanTaxonomyDraft(transaction.QueryRow(ctx, taxonomyDraftSelect+` WHERE tenant_id=$1 AND run_id=$2 FOR UPDATE`,
		job.TenantID, job.RunID)); err != nil {
		return nil, fmt.Errorf("lock draft worker metadata: %w", err)
	}

	return run, nil
}

func draftSnapshotCurrent(ctx context.Context, transaction tenantWriteTx,
	job *models.TaxonomyJob, run *models.TaxonomyRun,
) (bool, error) {
	private, err := isPrivateTaxonomyGeneration(run)
	if err != nil {
		return false, err
	}

	expectedStatus, state := models.TaxonomyRunStatusRunning, "building"
	if job.Kind == "draft_catchup" {
		expectedStatus, state = models.TaxonomyRunStatusSucceeded, "applying"
	}

	if !private || run.Status != expectedStatus || jsonutil.ObjectString(run.Params, "generation_mode") != "draft" {
		return false, nil
	}

	var current bool

	err = transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_drafts draft
  JOIN taxonomy_active_runs active ON active.tenant_id=draft.tenant_id AND active.run_id=draft.base_run_id
  JOIN taxonomy_runs base ON base.id=draft.base_run_id AND base.tenant_id=draft.tenant_id
  WHERE draft.tenant_id=$1 AND draft.run_id=$2 AND draft.job_id=$3 AND draft.state=$4
  AND active.scope_type='directory' AND active.source_type='' AND active.source_id='' AND active.field_id=''
  AND base.curation_revision=draft.base_revision AND taxonomy_classification_tree_hash(base.id)=draft.base_hash)`,
		job.TenantID, job.RunID, job.ID, state).Scan(&current)
	if err != nil {
		return false, fmt.Errorf("check private draft base snapshot: %w", err)
	}

	if current && job.Kind == "draft_catchup" {
		draft, err := scanTaxonomyDraft(transaction.QueryRow(ctx, taxonomyDraftSelect+` WHERE tenant_id=$1 AND run_id=$2`,
			job.TenantID, job.RunID))
		if err != nil {
			return false, err
		}

		return draftReviewCurrent(ctx, transaction, draft)
	}

	return current, nil
}

func completePrivateDraft(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob, run *models.TaxonomyRun) error {
	if job.Kind != "draft" {
		return nil
	}

	updated, err := transaction.Exec(ctx, `UPDATE taxonomy_drafts SET state='ready',updated_at=clock_timestamp()
  WHERE tenant_id=$1 AND run_id=$2 AND job_id=$3 AND state='building'`, job.TenantID, run.ID, job.ID)
	if err != nil {
		return fmt.Errorf("finish private draft generation: %w", err)
	}

	if updated.RowsAffected() != 1 {
		return huberrors.NewConflictError("this draft is no longer awaiting generation")
	}

	updated, err = transaction.Exec(ctx, `UPDATE taxonomy_runs SET status='succeeded',finished_at=clock_timestamp(),
  started_at=COALESCE(started_at,created_at),updated_at=clock_timestamp(),
  node_count=(SELECT count(*) FROM taxonomy_nodes WHERE run_id=$2 AND removed_at IS NULL),
  cluster_count=(SELECT count(*) FROM taxonomy_nodes WHERE run_id=$2 AND parent_id=$3 AND removed_at IS NULL)
  WHERE tenant_id=$1 AND id=$2 AND status='running' AND params->>'generation_mode'='draft'
  AND NOT params ? 'generation_published_at'`, job.TenantID, run.ID, job.TreeID)
	if err != nil {
		return fmt.Errorf("finish private draft run: %w", err)
	}

	if updated.RowsAffected() != 1 {
		return huberrors.NewConflictError("this draft run is no longer awaiting generation")
	}

	run.Status = models.TaxonomyRunStatusSucceeded

	return nil
}

func finishDraftGenerationFailure(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob, state string) error {
	if (job.Kind != "draft" && job.Kind != "draft_catchup") || (state != "failed" && state != "unsupported" && state != "stale") {
		return nil
	}

	draftState, previous := "failed", "building"
	if job.Kind == "draft_catchup" {
		draftState, previous = "ready", "applying"
	}

	if state == "stale" {
		draftState = "stale"

		if job.Kind == "draft_catchup" {
			draft, err := scanTaxonomyDraft(transaction.QueryRow(ctx, taxonomyDraftSelect+` WHERE tenant_id=$1 AND run_id=$2`,
				job.TenantID, job.RunID))
			if err != nil {
				return err
			}

			current, err := draftReviewCurrent(ctx, transaction, draft)
			if err != nil {
				return err
			}

			if current {
				draftState = "ready"
			}
		}
	}

	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_drafts SET state=$4,updated_at=clock_timestamp()
  WHERE tenant_id=$1 AND run_id=$2 AND job_id=$3 AND state=$5`, job.TenantID, job.RunID, job.ID, draftState, previous); err != nil {
		return fmt.Errorf("finish failed private draft: %w", err)
	}

	if job.Kind == "draft_catchup" {
		return nil
	}

	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_runs SET status='failed',finished_at=clock_timestamp(),updated_at=clock_timestamp(),
  error='Start over generation did not complete.',error_code='generation_failed'
  WHERE tenant_id=$1 AND id=$2 AND status IN ('pending','running') AND params->>'generation_mode'='draft'
  AND NOT params ? 'generation_published_at'`, job.TenantID, job.RunID); err != nil {
		return fmt.Errorf("finish failed draft run: %w", err)
	}

	return nil
}
