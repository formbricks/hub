package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// CheckpointDiscoveryBatch validates its lease/source snapshot before staging additions.
func (r *TaxonomyJobsRepository) CheckpointDiscoveryBatch(ctx context.Context,
	batch models.TaxonomyDiscoveryBatch, response models.TaxonomyDiscoverResponse,
) (bool, error) {
	jobID, err := uuid.Parse(batch.Request.JobID)
	if err != nil {
		return false, fmt.Errorf("parse discovery job: %w", err)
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

		if err := requireTaxonomyBatchLease(ctx, transaction, job, batch.Token); err != nil {
			return err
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

		var hash string
		if err := transaction.QueryRow(ctx, `SELECT taxonomy_discovery_tree_hash($1)`, job.ID).Scan(&hash); err != nil {
			return fmt.Errorf("check dispatched discovery vocabulary: %w", err)
		}

		if job.Phase != "discovery" || hash != batch.CandidateHash {
			finished = true

			return setClassificationJobTerminal(ctx, transaction, job, "stale", "discovery_source_changed")
		}

		usage, err := json.Marshal(response.Usage)
		if err != nil {
			return fmt.Errorf("encode discovery usage: %w", err)
		}

		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_discovery_batches
 (job_id,tenant_id,token,status,reason,record_count,provider,model,usage,tree_revision)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10)`, job.ID, job.TenantID, batch.Token, response.Status,
			response.Reason, len(ids), response.Provider, response.Model, usage, batch.Request.TreeRevision); err != nil {
			return fmt.Errorf("save discovery compute provenance: %w", err)
		}

		if response.Status == models.TaxonomyClassifyCompleted {
			if len(batch.Request.Topics)+len(response.Candidates) > models.MaxCuratedTaxonomyTopics {
				finished = true

				return setClassificationJobTerminal(ctx, transaction, job, "unsupported", "processing_limit")
			}

			if err := stageDiscoveryCandidates(ctx, transaction, job, batch.Token, response.Candidates, ids); err != nil {
				return err
			}
		}

		state := string(response.Status)
		if response.Status == models.TaxonomyClassifyFailed {
			state = "pending"
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_discovery_inputs SET
 state=CASE WHEN $4='pending' AND attempts >= $5 THEN 'failed' ELSE $4 END,updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=ANY($3)`, job.TenantID, job.ID, ids, state,
			models.TaxonomyJobMaxAttempts); err != nil {
			return fmt.Errorf("checkpoint discovery input states: %w", err)
		}

		if err := finishDiscoveryInputs(ctx, transaction, job); err != nil {
			return err
		}

		finished = job.State != "queued" && job.State != "running"

		return releaseTaxonomyBatch(ctx, transaction, job, batch.Token)
	})
	if err != nil {
		return false, fmt.Errorf("checkpoint taxonomy discovery: %w", err)
	}

	return finished, nil
}

func stageDiscoveryCandidates(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	token uuid.UUID, candidates []models.TaxonomyDiscoveryCandidate, dispatchedIDs []uuid.UUID,
) error {
	for _, candidate := range candidates {
		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_discovery_candidates(job_id,tenant_id,id,parent_id,label,batch_token)
 VALUES($1,$2,$3,$4,$5,$6)`, job.ID, job.TenantID, candidate.ID, candidate.ParentID, candidate.Label, token); err != nil {
			return fmt.Errorf("stage proposed topic identity: %w", err)
		}

		for _, support := range candidate.Support {
			evidence, err := json.Marshal(support.Evidence)
			if err != nil {
				return fmt.Errorf("encode discovery evidence positions: %w", err)
			}

			inserted, err := transaction.Exec(ctx, `INSERT INTO taxonomy_discovery_support
 (job_id,tenant_id,candidate_id,feedback_record_id,source_hash,evidence)
 SELECT $1::uuid,$2::varchar(255),$3::uuid,feedback_record_id,source_hash,$6::jsonb FROM taxonomy_classification_inputs
 WHERE job_id=$1 AND tenant_id=$2 AND feedback_record_id=$4 AND source_hash=$5::char(64) AND feedback_record_id=ANY($7::uuid[])`,
				job.ID, job.TenantID, candidate.ID, support.RecordID, support.SourceHash, evidence, dispatchedIDs)
			if err != nil {
				return fmt.Errorf("stage original topic support: %w", err)
			}

			if inserted.RowsAffected() != 1 {
				return huberrors.NewConflictError("discovery support no longer matches the dispatched originals")
			}
		}
	}

	return nil
}
