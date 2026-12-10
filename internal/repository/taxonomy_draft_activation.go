package repository

import (
	"context"
	"fmt"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// The caller holds the dataset/base/target/job/source locks and has rechecked the complete snapshot.
// Assignments, run completion, pointer, draft and job status become visible in the same commit.
func activateAppliedDraft(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob, run *models.TaxonomyRun) error {
	if job.Kind != "draft_catchup" {
		return nil
	}

	var baseRunID string
	if err := transaction.QueryRow(ctx, `SELECT base_run_id::text FROM taxonomy_drafts
  WHERE tenant_id=$1 AND run_id=$2 AND job_id=$3 AND state='applying'`, job.TenantID, run.ID, job.ID).Scan(&baseRunID); err != nil {
		return fmt.Errorf("read draft routing precondition: %w", err)
	}

	if err := rependUncoveredDraftInputs(ctx, transaction, job); err != nil {
		return err
	}

	updated, err := transaction.Exec(ctx, `UPDATE taxonomy_active_runs SET run_id=$3,activated_at=clock_timestamp()
  WHERE tenant_id=$1 AND run_id=$2::uuid AND scope_type='directory' AND source_type='' AND source_id='' AND field_id=''`,
		job.TenantID, baseRunID, run.ID)
	if err != nil {
		return fmt.Errorf("switch applied draft routing: %w", err)
	}

	if updated.RowsAffected() != 1 {
		return huberrors.NewConflictError("the live tree changed before draft activation")
	}

	updated, err = transaction.Exec(ctx, `UPDATE taxonomy_runs SET status='succeeded',finished_at=clock_timestamp(),
  updated_at=clock_timestamp(),
  record_count=$3,params=params||jsonb_build_object('generation_published_at',clock_timestamp())
  WHERE tenant_id=$1 AND id=$2 AND status='succeeded' AND params->>'generation_mode'='draft'
  AND NOT params ? 'generation_published_at'`, job.TenantID, run.ID, job.RecordCount)
	if err != nil {
		return fmt.Errorf("publish applied draft run: %w", err)
	}

	if updated.RowsAffected() != 1 {
		return huberrors.NewConflictError("this private draft is no longer publishable")
	}

	updated, err = transaction.Exec(ctx, `UPDATE taxonomy_drafts SET state='applied',updated_at=clock_timestamp()
  WHERE tenant_id=$1 AND run_id=$2 AND job_id=$3 AND state='applying'`, job.TenantID, run.ID, job.ID)
	if err != nil {
		return fmt.Errorf("complete draft Apply: %w", err)
	}

	if updated.RowsAffected() != 1 {
		return huberrors.NewConflictError("the draft decision changed before activation")
	}

	return nil
}

// Old-live incoming work may have acknowledged a post-cutoff original while Apply was running.
// Preserve the finite catch-up roster and atomically make every uncovered eligible original pending
// on the replacement. Lock originals before their receipts, as source writers do; old-run worker
// tokens cannot acknowledge a receipt after routing changes.
func rependUncoveredDraftInputs(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob) error {
	_, err := transaction.Exec(ctx, `WITH originals AS MATERIALIZED (
 SELECT fr.id FROM feedback_records fr WHERE fr.tenant_id=$1
 AND `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM taxonomy_classification_inputs input
  WHERE input.tenant_id=$1 AND input.job_id=$2 AND input.feedback_record_id=fr.id)
 ORDER BY fr.id FOR SHARE OF fr
 ), versions AS (
 INSERT INTO taxonomy_classification_source_versions(tenant_id,feedback_record_id,version)
 SELECT $1,originals.id,COALESCE(change.version,nextval('taxonomy_classification_changes_version_seq'))
 FROM originals LEFT JOIN taxonomy_classification_changes change
 ON change.tenant_id=$1 AND change.feedback_record_id=originals.id
 ON CONFLICT(tenant_id,feedback_record_id) DO UPDATE SET version=taxonomy_classification_source_versions.version
 RETURNING feedback_record_id,version
 ) INSERT INTO taxonomy_classification_changes(tenant_id,feedback_record_id,version)
 SELECT $1,feedback_record_id,version FROM versions
 ON CONFLICT(tenant_id,feedback_record_id) DO UPDATE SET
 version=EXCLUDED.version,claimed_job_id=NULL,updated_at=clock_timestamp()`, job.TenantID, job.ID)
	if err != nil {
		return fmt.Errorf("retain post-cutoff originals for replacement classification: %w", err)
	}

	return nil
}
