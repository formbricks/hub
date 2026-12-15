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

// ResumeJob retains every completed checkpoint and the immutable receiving snapshot.
func (r *TaxonomyJobsRepository) ResumeJob(ctx context.Context, jobID uuid.UUID,
	request models.ResumeTaxonomyJobRequest,
) (*models.TaxonomyJob, error) {
	hash, err := curationRequestHash(struct {
		Operation string
		JobID     uuid.UUID
		Request   models.ResumeTaxonomyJobRequest
	}{"resume", jobID, request})
	if err != nil {
		return nil, err
	}

	var (
		result  *models.TaxonomyJob
		refusal error
	)

	err = withTenantWritePoolTx(ctx, r.db, []string{request.TenantID}, func(transaction tenantWriteTx) error {
		job, run, err := lockClassificationJob(ctx, transaction, request.TenantID, jobID)
		if err != nil {
			return err
		}

		result, err = readClassificationJobRequest(ctx, transaction, request.TenantID, request.MutationID, hash)
		if err == nil {
			return nil
		}

		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		budgetPaused := job.State == "incomplete" && job.Reason != nil && *job.Reason == "processing_budget"

		recoverableFailure := (job.State == "failed" || job.State == "unsupported" || job.State == "incomplete") && !budgetPaused &&
			(job.Kind == "refresh" || job.Kind == "incoming" || job.Kind == "weekly")
		if !job.Resumable || (!budgetPaused && !recoverableFailure) {
			return huberrors.NewConflictError("only paused or unfinished recoverable live-tree work can be resumed")
		}

		if request.ExpectedRevision != job.TreeRevision {
			return huberrors.NewConflictError("reload the job's frozen tree revision before Resume")
		}

		current, err := reviewTaxonomyJobSnapshot(ctx, transaction, job, run)
		if err != nil {
			return err
		}

		if !current {
			refusal = huberrors.NewConflictError("the frozen snapshot changed; start fresh work after reviewing the live tree")

			return nil // Commit the stale state written by the snapshot guard.
		}

		var otherOpen bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_classification_jobs
 WHERE tenant_id=$1 AND kind=$2 AND id<>$3 AND state IN ('queued','running'))`, job.TenantID, job.Kind, job.ID).
			Scan(&otherOpen); err != nil {
			return fmt.Errorf("check competing Resume window: %w", err)
		}

		if otherOpen {
			return huberrors.NewConflictError("another job of this kind is active for the dataset")
		}

		if recoverableFailure {
			table := "taxonomy_classification_inputs"
			minimumAttempts := 0

			if job.Phase == "discovery" {
				table = "taxonomy_discovery_inputs"
				minimumAttempts = 1
			}
			// Fixed table names only. Resume preserves each original's lifetime semantic-attempt cap.
			updated, err := transaction.Exec(ctx, `UPDATE `+table+` SET state='pending',updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND state IN ('failed','incomplete','unsupported') AND attempts>=$4 AND attempts<$3`,
				job.TenantID, job.ID, models.TaxonomyJobMaxAttempts, minimumAttempts)
			if err != nil {
				return fmt.Errorf("resume unfinished taxonomy checkpoints: %w", err)
			}

			if updated.RowsAffected() == 0 {
				pending, err := hasPendingDiscoveryForResume(ctx, transaction, job)
				if err != nil {
					return err
				}

				if !pending {
					return huberrors.NewConflictError("unfinished originals exhausted their attempts; start a new Refresh")
				}
			}
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs
 SET state='queued',reason=NULL,budget_compute_batch_limit=$3,budget_active_milliseconds_limit=$4,
 provider_retry_count=0,budget_compute_batches=0,budget_active_milliseconds=0,resume_count=resume_count+1,updated_at=NOW()
 WHERE tenant_id=$1 AND id=$2`, job.TenantID, job.ID, r.limits.MaxComputeBatches, r.limits.ActiveComputeMilliseconds()); err != nil {
			return fmt.Errorf("grant taxonomy processing window: %w", err)
		}

		if err := recordClassificationJobRequest(ctx, transaction, taxonomyJobRequestReceipt{
			tenantID: job.TenantID, jobID: job.ID, requestID: request.MutationID, requestHash: hash, actorID: request.ActorID, operation: "resume",
		}); err != nil {
			return err
		}

		result, err = scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND id=$2`,
			job.TenantID, job.ID))

		return err
	})
	if err != nil {
		return nil, err
	}

	if refusal != nil {
		return nil, refusal
	}

	return result, nil
}

// A permanent discovery failure can leave eligible inputs pending after all attempted inputs are exhausted.
func hasPendingDiscoveryForResume(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob) (bool, error) {
	if job.Phase != "discovery" ||
		!models.IsPermanentTaxonomyProviderFailure(models.TaxonomyClassifyStatus(job.State), job.Reason) {
		return false, nil
	}

	var pending bool

	if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_discovery_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND state='pending' AND attempts<$3)`,
		job.TenantID, job.ID, models.TaxonomyJobMaxAttempts).Scan(&pending); err != nil {
		return false, fmt.Errorf("check pending discovery inputs for Resume: %w", err)
	}

	return pending, nil
}
