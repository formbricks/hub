package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// CheckpointClassificationBatch fences expired workers and atomically publishes the final batch.
func (r *TaxonomyJobsRepository) CheckpointClassificationBatch(ctx context.Context,
	batch models.TaxonomyClassificationBatch, results []models.TaxonomyClassifyRecordResult,
) (bool, error) {
	jobID, err := uuid.Parse(batch.Request.JobID)
	if err != nil {
		return false, fmt.Errorf("parse classification job: %w", err)
	}

	finished := false

	err = withTenantWritePoolTx(ctx, r.db, []string{batch.Request.TenantID}, func(transaction tenantWriteTx) error {
		job, run, err := lockClassificationJob(ctx, transaction, batch.Request.TenantID, jobID)
		if err != nil {
			return err
		}

		if job.State != "queued" && job.State != "running" {
			finished = true

			return nil
		}

		var validLease bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_classification_leases
 WHERE tenant_id=$1 AND job_id=$2 AND token=$3 AND expires_at>clock_timestamp())`, job.TenantID, job.ID,
			batch.Token).Scan(&validLease); err != nil {
			return fmt.Errorf("check classification lease: %w", err)
		}

		if !validLease {
			return huberrors.NewConflictError("the classification batch lease expired or was replaced")
		}

		current, err := classificationSnapshotCurrent(ctx, transaction, job, run)
		if err != nil || !current {
			finished = !current

			return err
		}

		ids := make([]uuid.UUID, 0, len(batch.Request.Records))
		for _, record := range batch.Request.Records {
			ids = append(ids, record.ID)
		}

		current, err = lockClassificationSources(ctx, transaction, job, ids)
		if err != nil || !current {
			finished = !current

			return err
		}

		for _, result := range results {
			encoded, err := json.Marshal(result)
			if err != nil {
				return fmt.Errorf("encode classification checkpoint: %w", err)
			}

			state := string(result.Status)
			if result.Status == models.TaxonomyClassifyFailed {
				state = "pending"
			}

			if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_inputs
 SET state=CASE WHEN $4='pending' AND attempts >= $7 THEN 'failed' ELSE $4 END,result=$5::jsonb,updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=$3 AND source_hash=$6`, job.TenantID, job.ID,
				result.ID, state, encoded, result.SourceHash, models.TaxonomyJobMaxAttempts); err != nil {
				return fmt.Errorf("save classification checkpoint: %w", err)
			}
		}

		if _, err := transaction.Exec(ctx, `DELETE FROM taxonomy_classification_leases
 WHERE tenant_id=$1 AND job_id=$2 AND token=$3`, job.TenantID, job.ID, batch.Token); err != nil {
			return fmt.Errorf("release classification batch: %w", err)
		}

		finished, err = finishClassificationInputs(ctx, transaction, job, run)

		return err
	})
	if err != nil {
		return false, fmt.Errorf("checkpoint taxonomy batch: %w", err)
	}

	return finished, nil
}

// A nil ID list checks the entire finite manifest at publication; deleted originals have already
// cascaded out of staging. Ordered source locks prevent an update or erasure racing publication.
func lockClassificationSources(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	ids []uuid.UUID,
) (bool, error) {
	rows, err := transaction.Query(ctx, `SELECT input.input_hash=taxonomy_classification_input_hash(fr)
 AND `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL FROM taxonomy_classification_inputs input JOIN feedback_records fr
 ON fr.id=input.feedback_record_id AND fr.tenant_id=input.tenant_id
 WHERE input.tenant_id=$1 AND input.job_id=$2 AND ($3::uuid[] IS NULL OR fr.id=ANY($3)) ORDER BY fr.id FOR SHARE OF fr`,
		job.TenantID, job.ID, ids)
	if err != nil {
		return false, fmt.Errorf("lock classification sources: %w", err)
	}
	defer rows.Close()

	current := true

	for rows.Next() {
		var unchanged bool
		if err := rows.Scan(&unchanged); err != nil {
			return false, fmt.Errorf("scan classification source guard: %w", err)
		}

		current = current && unchanged
	}

	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate classification source guards: %w", err)
	}

	rows.Close()

	if !current {
		return false, setClassificationJobTerminal(ctx, transaction, job, "stale", "source_changed")
	}

	return true, nil
}
