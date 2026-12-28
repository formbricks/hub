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

		// This compute response returned normally. Settle its actual elapsed time before any
		// terminal cleanup, which reserves the conservative charge for abandoned admissions.
		if err := releaseTaxonomyBatch(ctx, transaction, job, batch.Token); err != nil {
			return err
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
			response.Candidates, err = reconcileDiscoverySupport(ctx, transaction, job, batch.Request, response.Candidates)
			if err != nil {
				return err
			}

			over, err := discoveryProposalsOverTopicLimit(ctx, transaction, job, run, len(batch.Request.Topics),
				len(response.Candidates))
			if err != nil {
				return err
			}

			switch {
			case over && isLiveTreeTaxonomyJob(job.Kind):
				// A curated add filled the tree during discovery. The curator's tree wins: this
				// batch stages none of its proposals, even those that would fit, and its records
				// are still classified against the curated tree.
				response.Candidates = nil
			case over:
				finished = true

				return setClassificationJobTerminal(ctx, transaction, job, "unsupported", "processing_limit")
			}

			staged, err := stageDiscoveryCandidates(ctx, transaction, job, batch.Token, response.Candidates, ids)
			if err != nil {
				return err
			}

			if !staged {
				// An invented UUID can already belong to a hidden/retired/foreign topic or another
				// in-flight proposal. Treat it as bounded invalid compute output, never a SQL crash
				// after historical classification. Only a boolean namespace check crosses tenants.
				response.Status = models.TaxonomyClassifyFailed

				if _, err := transaction.Exec(ctx, `UPDATE taxonomy_discovery_batches SET status='failed',reason='invalid_output'
 WHERE job_id=$1 AND tenant_id=$2 AND token=$3`, job.ID, job.TenantID, batch.Token); err != nil {
					return fmt.Errorf("record reused discovery identity: %w", err)
				}
			}
		}

		state := string(response.Status)
		if response.Status == models.TaxonomyClassifyFailed {
			state = "pending"
		}

		transient := response.Status == models.TaxonomyClassifyFailed && response.Reason != nil && *response.Reason == "provider_unavailable"
		if err := checkpointTaxonomyProviderRetry(ctx, transaction, job, transient); err != nil {
			return err
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_discovery_inputs SET
 state=CASE WHEN $4='pending' AND NOT $6 AND attempts >= $5 THEN 'failed' ELSE $4 END,
 attempts=attempts-CASE WHEN $6 THEN 1 ELSE 0 END,updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=ANY($3)`, job.TenantID, job.ID, ids, state,
			models.TaxonomyJobMaxAttempts, transient); err != nil {
			return fmt.Errorf("checkpoint discovery input states: %w", err)
		}

		if models.IsPermanentTaxonomyProviderFailure(response.Status, response.Reason) {
			finished = true

			return finishPermanentTaxonomyProviderFailure(ctx, transaction, job, *response.Reason)
		}

		if err := finishDiscoveryInputs(ctx, transaction, job); err != nil {
			return err
		}

		finished = job.State != "queued" && job.State != "running"

		return nil
	})
	if err != nil {
		return false, fmt.Errorf("checkpoint taxonomy discovery: %w", err)
	}

	return finished, nil
}

func stageDiscoveryCandidates(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	token uuid.UUID, candidates []models.TaxonomyDiscoveryCandidate, dispatchedIDs []uuid.UUID,
) (bool, error) {
	if len(candidates) == 0 {
		return true, nil
	}

	identities := make([]uuid.UUID, 0, len(candidates))
	for _, candidate := range candidates {
		identities = append(identities, candidate.ID)
	}

	var exists bool
	if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_nodes WHERE id=ANY($1))`, identities).Scan(&exists); err != nil {
		return false, fmt.Errorf("check proposed topic identity namespace: %w", err)
	}

	if exists {
		return false, nil
	}

	encoded, err := json.Marshal(candidates)
	if err != nil {
		return false, fmt.Errorf("encode proposed topic identities: %w", err)
	}

	var staged int
	if err := transaction.QueryRow(ctx, `WITH reserved AS (
 INSERT INTO taxonomy_discovery_candidates(job_id,tenant_id,id,parent_id,label,batch_token)
 SELECT $1::uuid,$2::varchar(255),candidate.id,candidate.parent_id,candidate.label,$3::uuid
 FROM jsonb_to_recordset($4::jsonb) candidate(id uuid,parent_id uuid,label text) ORDER BY candidate.id
 ON CONFLICT(id) DO NOTHING RETURNING id
 ) SELECT count(*) FROM reserved`, job.ID, job.TenantID, token, encoded).Scan(&staged); err != nil {
		return false, fmt.Errorf("reserve proposed topic identities: %w", err)
	}

	if staged != len(candidates) {
		if _, err := transaction.Exec(ctx, `DELETE FROM taxonomy_discovery_candidates WHERE job_id=$1 AND tenant_id=$2 AND batch_token=$3`,
			job.ID, job.TenantID, token); err != nil {
			return false, fmt.Errorf("release incomplete topic identity reservation: %w", err)
		}

		return false, nil
	}

	for _, candidate := range candidates {
		for _, support := range candidate.Support {
			evidence, err := json.Marshal(support.Evidence)
			if err != nil {
				return false, fmt.Errorf("encode discovery evidence positions: %w", err)
			}

			inserted, err := transaction.Exec(ctx, `INSERT INTO taxonomy_discovery_support
 (job_id,tenant_id,candidate_id,feedback_record_id,source_hash,evidence)
 SELECT $1::uuid,$2::varchar(255),$3::uuid,feedback_record_id,source_hash,$6::jsonb FROM taxonomy_classification_inputs
 WHERE job_id=$1 AND tenant_id=$2 AND feedback_record_id=$4 AND source_hash=$5::char(64) AND feedback_record_id=ANY($7::uuid[])`,
				job.ID, job.TenantID, candidate.ID, support.RecordID, support.SourceHash, evidence, dispatchedIDs)
			if err != nil {
				return false, fmt.Errorf("stage original topic support: %w", err)
			}

			if inserted.RowsAffected() != 1 {
				return false, huberrors.NewConflictError("discovery support no longer matches the dispatched originals")
			}
		}
	}

	return true, nil
}

// discoveryProposalsOverTopicLimit reports whether staging count more proposals would pass the topic
// limit. A private tree counts the vocabulary it offered. A live tree counts its live topics and
// every proposal the job already staged, because a batch claimed while the tree was full offers
// none of them: staged proposals stay bounded by the room the curated tree leaves. Staged proposals
// that can no longer be placed still count, which keeps the bound conservative.
func discoveryProposalsOverTopicLimit(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun, offered, count int,
) (bool, error) {
	if count == 0 {
		return false, nil
	}

	if !isLiveTreeTaxonomyJob(job.Kind) {
		return offered+count > models.MaxCuratedTaxonomyTopics, nil
	}

	var total int
	if err := transaction.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM taxonomy_nodes WHERE run_id=$3 AND node_type<>'root' AND removed_at IS NULL)+
 (SELECT count(*) FROM taxonomy_discovery_candidates candidate WHERE candidate.job_id=$1 AND candidate.tenant_id=$2
 AND NOT candidate.discarded AND NOT EXISTS(SELECT 1 FROM taxonomy_nodes node WHERE node.run_id=$3 AND node.id=candidate.id))`,
		job.ID, job.TenantID, run.ID).Scan(&total); err != nil {
		return false, fmt.Errorf("count live topics and staged proposals: %w", err)
	}

	return total+count > models.MaxCuratedTaxonomyTopics, nil
}
