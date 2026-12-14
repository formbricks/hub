package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

// ClaimDiscoveryBatch claims finite sample work; no source or job lock spans provider HTTP.
func (r *TaxonomyJobsRepository) ClaimDiscoveryBatch(ctx context.Context, tenantID string,
	jobID uuid.UUID,
) (*models.TaxonomyDiscoveryBatch, error) {
	var batch *models.TaxonomyDiscoveryBatch

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		job, run, err := lockClassificationJob(ctx, transaction, tenantID, jobID)
		if err != nil {
			return err
		}

		if (job.State != "queued" && job.State != "running") || job.Phase != "discovery" {
			return nil
		}

		current, err := classificationSnapshotCurrent(ctx, transaction, job, run)
		if err != nil || !current {
			return err
		}

		token, err := leaseTaxonomyBatch(ctx, transaction, job)
		if err != nil {
			return err
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_discovery_inputs SET state='failed',updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND state='pending' AND attempts >= $3`, tenantID, jobID,
			models.TaxonomyJobMaxAttempts); err != nil {
			return fmt.Errorf("bound interrupted discovery attempts: %w", err)
		}

		request, hash, err := readTaxonomyJobVocabulary(ctx, transaction, job, run)
		if err != nil || request == nil {
			return err
		}

		if err := readTaxonomyBatchInputs(ctx, transaction, job, request); err != nil {
			return err
		}

		if job.State == "stale" {
			return nil
		}

		if len(request.Records) == 0 {
			if err := finishDiscoveryInputs(ctx, transaction, job); err != nil {
				return err
			}

			return releaseTaxonomyBatch(ctx, transaction, job, token)
		}

		exclusions, err := readDiscoveryExclusions(ctx, transaction, job, run)
		if err != nil {
			return err
		}

		if err := packTaxonomyBatch(request, exclusions, true); err != nil {
			return err
		}

		admitted, err := reserveTaxonomyComputeBatch(ctx, transaction, job, token)
		if err != nil || !admitted {
			return err
		}

		ids := make([]uuid.UUID, 0, len(request.Records))
		for _, record := range request.Records {
			ids = append(ids, record.ID)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_discovery_inputs SET attempts=attempts+1,updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=ANY($3)`, tenantID, jobID, ids); err != nil {
			return fmt.Errorf("record compute attempt: %w", err)
		}

		var attempt int
		if err := transaction.QueryRow(ctx, `SELECT provider_retry_count+1
 FROM taxonomy_classification_jobs
 WHERE tenant_id=$1
 AND id=$2`,
			tenantID, jobID).Scan(&attempt); err != nil {
			return fmt.Errorf("read provider retry ordinal: %w", err)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs SET state='running',updated_at=NOW()
 WHERE tenant_id=$1 AND id=$2`, tenantID, jobID); err != nil {
			return fmt.Errorf("start discovery batch: %w", err)
		}

		batch = &models.TaxonomyDiscoveryBatch{
			Token: token, Attempt: attempt, CandidateHash: hash,
			Request: models.TaxonomyDiscoverRequest{TaxonomyClassifyRequest: *request, ExcludedConcepts: exclusions},
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("claim taxonomy discovery batch: %w", err)
	}

	return batch, nil
}

func finishDiscoveryInputs(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob) error {
	var pending, completed, failed, unsupported, incomplete int64
	if err := transaction.QueryRow(ctx, `SELECT count(*) FILTER(WHERE state='pending'),count(*) FILTER(WHERE state='completed'),
 count(*) FILTER(WHERE state='failed'),count(*) FILTER(WHERE state='unsupported'),count(*) FILTER(WHERE state='incomplete')
 FROM taxonomy_discovery_inputs WHERE tenant_id=$1 AND job_id=$2`, job.TenantID, job.ID).
		Scan(&pending, &completed, &failed, &unsupported, &incomplete); err != nil {
		return fmt.Errorf("count discovery progress: %w", err)
	}

	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs SET discovery_completed_count=$3,
 discovery_candidate_count=(SELECT count(*) FROM taxonomy_discovery_candidates WHERE job_id=$2 AND tenant_id=$1 AND NOT discarded),
 updated_at=NOW() WHERE tenant_id=$1 AND id=$2`, job.TenantID, job.ID, completed); err != nil {
		return fmt.Errorf("checkpoint discovery progress: %w", err)
	}

	if pending > 0 {
		return nil
	}

	if failed+unsupported+incomplete > 0 {
		state, reason := "failed", "discovery_failed"
		if unsupported > 0 {
			state, reason = "unsupported", "processing_limit"
		} else if incomplete > 0 {
			state, reason = "incomplete", "processing_incomplete"
		}

		// Erasure reconciles the complete frozen roster, not only the discovery sample.
		progress, err := readClassificationProgress(ctx, transaction, job)
		if err != nil {
			return err
		}

		if err := saveClassificationProgress(ctx, transaction, job, progress, true); err != nil {
			return err
		}

		return setClassificationJobTerminal(ctx, transaction, job, state, reason)
	}

	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs
 SET phase='classification',discovery_tree_hash=taxonomy_discovery_tree_hash(id),updated_at=NOW()
 WHERE tenant_id=$1 AND id=$2`, job.TenantID, job.ID); err != nil {
		return fmt.Errorf("freeze discovered taxonomy for history classification: %w", err)
	}

	job.Phase = "classification"

	return nil
}
