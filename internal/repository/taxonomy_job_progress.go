package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

type classificationProgress struct{ pending, completed, failed, unsupported, incomplete int64 }

func readClassificationProgress(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob) (classificationProgress, error) {
	var progress classificationProgress
	if err := transaction.QueryRow(ctx, `SELECT pending,completed,failed,unsupported,incomplete
 FROM taxonomy_classification_progress WHERE tenant_id=$1 AND job_id=$2`, job.TenantID, job.ID).
		Scan(&progress.pending, &progress.completed, &progress.failed, &progress.unsupported, &progress.incomplete); err != nil {
		return progress, fmt.Errorf("count classification progress: %w", err)
	}

	return progress, nil
}

func saveClassificationProgress(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	progress classificationProgress, terminal bool,
) error {
	remaining := progress.pending + progress.completed + progress.failed + progress.unsupported + progress.incomplete
	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs SET completed_count=$3,failed_count=$4,
 excluded_count=excluded_count+CASE WHEN $5 THEN record_count-$6-reconciled_erased_count ELSE 0 END,
 reconciled_erased_count=CASE WHEN $5 THEN record_count-$6 ELSE reconciled_erased_count END,updated_at=NOW()
 WHERE tenant_id=$1 AND id=$2`, job.TenantID, job.ID, progress.completed, progress.failed+progress.unsupported+progress.incomplete,
		terminal, remaining); err != nil {
		return fmt.Errorf("checkpoint classification progress: %w", err)
	}

	return nil
}

func finishClassificationInputs(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun,
) (bool, error) {
	progress, err := readClassificationProgress(ctx, transaction, job)
	if err != nil {
		return false, err
	}

	permanentFailure := models.IsPermanentTaxonomyProviderFailure(models.TaxonomyClassifyUnsupported, job.Reason)
	if progress.pending > 0 && !permanentFailure {
		return false, saveClassificationProgress(ctx, transaction, job, progress, false)
	}

	var (
		uncovered []uuid.UUID
		current   bool
	)
	if job.Kind == "draft_catchup" {
		uncovered, current, err = lockAppliedDraftSources(ctx, transaction, job)
	} else {
		current, err = lockClassificationSources(ctx, transaction, job, nil)
	}

	if err != nil || !current {
		return !current, err
	}

	if permanentFailure {
		// The provider cannot process the remainder with this configuration. Retain an
		// explicit outcome without spending attempts on originals never dispatched.
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_inputs SET
 state=CASE WHEN result->>'status' IN ('failed','unsupported','incomplete') THEN result->>'status' ELSE 'unsupported' END,
 result=CASE WHEN result->>'status' IN ('failed','unsupported','incomplete') THEN result
 ELSE jsonb_build_object('reason',$3::text) END,updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND state='pending'`, job.TenantID, job.ID, *job.Reason); err != nil {
			return false, fmt.Errorf("record undispatched classification outcomes: %w", err)
		}
	}
	// Recount after locking sources: an erasure may have committed while those locks were acquired.
	progress, err = readClassificationProgress(ctx, transaction, job)
	if err != nil {
		return false, err
	}

	if err := saveClassificationProgress(ctx, transaction, job, progress, true); err != nil {
		return false, err
	}

	if progress.failed+progress.unsupported+progress.incomplete > 0 {
		return finishClassificationFailure(ctx, transaction, job, run, progress)
	}

	published, err := publishDiscoveryCandidates(ctx, transaction, job, run)
	if err != nil || !published {
		return !published, err
	}

	if err := completePrivateDraft(ctx, transaction, job, run); err != nil {
		return false, err
	}

	if err := activateInitialGeneration(ctx, transaction, job, run); err != nil {
		return false, err
	}

	if err := publishClassificationAssignments(ctx, transaction, job, run); err != nil {
		return false, err
	}

	if err := activateAppliedDraft(ctx, transaction, job, run, uncovered); err != nil {
		return false, err
	}

	return true, setClassificationJobTerminal(ctx, transaction, job, "completed", "")
}

// FinalizeClassificationJob is independently recoverable after a committed checkpoint. Publication keeps its
// source guards and routing writes in one transaction, without a previously held counter lock.
func (r *TaxonomyJobsRepository) FinalizeClassificationJob(ctx context.Context, tenantID string, jobID uuid.UUID) (bool, error) {
	finished := false
	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		job, run, err := lockClassificationJob(ctx, transaction, tenantID, jobID)
		if err != nil {
			return err
		}

		if job.State != "queued" && job.State != "running" {
			finished = true

			return nil
		}

		var leased bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1
 FROM taxonomy_classification_leases
 WHERE tenant_id=$1
 AND job_id=$2
 AND expires_at>clock_timestamp())`,
			tenantID, jobID).Scan(&leased); err != nil {
			return fmt.Errorf("check finalization lease: %w", err)
		}

		if leased {
			return nil
		}

		current, err := classificationSnapshotCurrent(ctx, transaction, job, run)
		if err != nil || !current {
			finished = !current

			return err
		}

		finished, err = finishClassificationInputs(ctx, transaction, job, run)

		return err
	})

	return finished, err
}
