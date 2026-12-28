package repository

import (
	"context"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

func finishClassificationFailure(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun, progress classificationProgress,
) (bool, error) {
	unsupported, incomplete := progress.unsupported, progress.incomplete

	// Live-tree work publishes successful originals even when peers cannot complete.
	// Initial/replacement trees stay private until their complete snapshot can be activated.
	if progress.completed > 0 && (job.Kind == "refresh" || job.Kind == "incoming" || job.Kind == "weekly") {
		published, err := publishDiscoveryCandidates(ctx, transaction, job, run)
		if err != nil || !published {
			return !published, err
		}

		if err := publishClassificationAssignments(ctx, transaction, job, run); err != nil {
			return false, err
		}

		// Only this job's guarded additions may advance its snapshot. The same vocabulary was
		// already classified as a proposed tree; later curator edits rebase the job like any other.
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs
 SET tree_revision=$3,tree_hash=taxonomy_classification_tree_hash(run_id),updated_at=clock_timestamp()
 WHERE tenant_id=$1 AND id=$2`, job.TenantID, job.ID, run.CurationRevision); err != nil {
			return false, fmt.Errorf("retain published taxonomy vocabulary: %w", err)
		}

		job.TreeRevision = run.CurationRevision
	}

	state, reason := "failed", "classification_failed"
	if unsupported > 0 {
		state, reason = "unsupported", "processing_limit"
	} else if incomplete > 0 {
		state, reason = "incomplete", "processing_incomplete"
	}

	if models.IsPermanentTaxonomyProviderFailure(models.TaxonomyClassifyUnsupported, job.Reason) {
		state, reason = "unsupported", *job.Reason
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
