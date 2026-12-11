package repository

import (
	"context"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

type classificationProgress struct{ pending, completed, failed, unsupported, incomplete int64 }

func readClassificationProgress(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob) (classificationProgress, error) {
	var progress classificationProgress
	if err := transaction.QueryRow(ctx, `SELECT count(*) FILTER(WHERE state='pending'),count(*) FILTER(WHERE state='completed'),
 count(*) FILTER(WHERE state='failed'),count(*) FILTER(WHERE state='unsupported'),count(*) FILTER(WHERE state='incomplete')
 FROM taxonomy_classification_inputs WHERE tenant_id=$1 AND job_id=$2`, job.TenantID, job.ID).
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
 excluded_count=excluded_count+CASE WHEN $5 THEN record_count-$6 ELSE 0 END,updated_at=NOW()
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

	if progress.pending > 0 {
		return false, saveClassificationProgress(ctx, transaction, job, progress, false)
	}

	current, err := lockClassificationSources(ctx, transaction, job, nil)
	if err != nil || !current {
		return !current, err
	}
	// Recount after locking sources: an erasure may have committed while those locks were acquired.
	progress, err = readClassificationProgress(ctx, transaction, job)
	if err != nil {
		return false, err
	}

	if err := saveClassificationProgress(ctx, transaction, job, progress, true); err != nil {
		return false, err
	}

	failed, unsupported, incomplete := progress.failed, progress.unsupported, progress.incomplete
	if failed+unsupported+incomplete > 0 {
		state, reason := "failed", "classification_failed"
		if unsupported > 0 {
			state, reason = "unsupported", "processing_limit"
		} else if incomplete > 0 {
			state, reason = "incomplete", "processing_incomplete"
		}

		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_record_processing
 (run_id,tenant_id,feedback_record_id,source_hash,state,reason)
 SELECT $3::uuid,tenant_id,feedback_record_id,source_hash,
 state,COALESCE(NULLIF(result->>'reason',''),CASE state WHEN 'unsupported' THEN 'processing_limit'
 WHEN 'incomplete' THEN 'processing_incomplete' ELSE 'classification_failed' END)
 FROM taxonomy_classification_inputs WHERE tenant_id=$1 AND job_id=$2 AND state<>'completed'
 ON CONFLICT(run_id,feedback_record_id) DO UPDATE SET source_hash=EXCLUDED.source_hash,
 state=EXCLUDED.state,reason=EXCLUDED.reason,updated_at=NOW()`, job.TenantID, job.ID, run.ID); err != nil {
			return false, fmt.Errorf("publish classification failure state: %w", err)
		}

		return true, setClassificationJobTerminal(ctx, transaction, job, state, reason)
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

	if err := activateAppliedDraft(ctx, transaction, job, run); err != nil {
		return false, err
	}

	return true, setClassificationJobTerminal(ctx, transaction, job, "completed", "")
}
