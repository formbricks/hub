package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

var errStoredTaxonomyContextInvalid = errors.New("stored applied taxonomy context is invalid")

// TaxonomyJobsRepository owns frozen input membership, checkpoints and additive publication.
type TaxonomyJobsRepository struct {
	db     *pgxpool.Pool
	limits models.TaxonomyProcessingLimits
}

// NewTaxonomyJobsRepository uses the same tenant and dataset serialization as curated edits.
func NewTaxonomyJobsRepository(db *pgxpool.Pool, limits models.TaxonomyProcessingLimits) *TaxonomyJobsRepository {
	return &TaxonomyJobsRepository{db: db, limits: limits}
}

const classificationJobSelect = `SELECT id,tenant_id,run_id,kind,state,phase,
 discovery_record_count,discovery_completed_count,discovery_candidate_count,tree_id,tree_revision,
 graph_id,graph_revision,configuration_revision,record_count,completed_count,failed_count,excluded_count,
 reason,cutoff,created_at,updated_at,budget_compute_batch_limit,budget_active_milliseconds_limit,
 budget_compute_batches,budget_active_milliseconds,total_compute_batches,total_active_milliseconds,resume_count,
 CASE WHEN state='incomplete' AND reason='processing_budget' THEN TRUE
 WHEN kind IN ('refresh','incoming','weekly') AND state IN ('failed','unsupported','incomplete') THEN
 CASE WHEN phase='discovery' THEN EXISTS(SELECT 1 FROM taxonomy_discovery_inputs input
 WHERE input.tenant_id=taxonomy_classification_jobs.tenant_id AND input.job_id=taxonomy_classification_jobs.id
 AND input.state IN ('failed','unsupported','incomplete') AND input.attempts>0 AND input.attempts<5)
 OR (state='unsupported' AND reason IN ('provider_invalid_request','unsupported_schema','provider_authentication','provider_permission')
 AND EXISTS(SELECT 1 FROM taxonomy_discovery_inputs input
 WHERE input.tenant_id=taxonomy_classification_jobs.tenant_id AND input.job_id=taxonomy_classification_jobs.id
 AND input.state='pending' AND input.attempts<5))
 ELSE EXISTS(SELECT 1 FROM taxonomy_classification_inputs input
 WHERE input.tenant_id=taxonomy_classification_jobs.tenant_id AND input.job_id=taxonomy_classification_jobs.id
 AND input.state IN ('failed','unsupported','incomplete') AND input.attempts<5) END ELSE FALSE END
 FROM taxonomy_classification_jobs`

func scanClassificationJob(row pgx.Row) (*models.TaxonomyJob, error) {
	var result models.TaxonomyJob

	job := &result
	if err := row.Scan(&job.ID, &job.TenantID, &job.RunID, &job.Kind, &job.State, &job.Phase,
		&job.DiscoveryRecordCount, &job.DiscoveryCompletedCount, &job.DiscoveryCandidateCount, &job.TreeID, &job.TreeRevision,
		&job.Context.GraphID, &job.Context.Revision, &job.Context.ConfigurationRevision,
		&job.RecordCount, &job.CompletedCount, &job.FailedCount, &job.ExcludedCount, &job.Reason,
		&job.Cutoff, &job.CreatedAt, &job.UpdatedAt, &job.Budget.ComputeBatchLimit, &job.Budget.ActiveComputeMillisecondsLimit,
		&job.Budget.ComputeBatches, &job.Budget.ActiveComputeMilliseconds, &job.Budget.TotalComputeBatches,
		&job.Budget.TotalActiveComputeMilliseconds, &job.Budget.ResumeCount, &job.Resumable); err != nil {
		return nil, fmt.Errorf("scan taxonomy job: %w", err)
	}

	return &result, nil
}

// GetJob never resolves a job outside the receiving tenant, including a known foreign job UUID.
func (r *TaxonomyJobsRepository) GetJob(ctx context.Context, tenantID string, id uuid.UUID) (*models.TaxonomyJob, error) {
	row, err := scanClassificationJob(r.db.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND id=$2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.NewNotFoundError("taxonomy_job", "taxonomy job not found")
	}

	if err != nil {
		return nil, fmt.Errorf("read taxonomy job: %w", err)
	}

	return row, nil
}

// CreateRefresh freezes committed source membership once; a retry never adds later arrivals to it.
func (r *TaxonomyJobsRepository) CreateRefresh(ctx context.Context, req models.CreateTaxonomyRefreshRequest) (*models.TaxonomyJob, error) {
	requestHash, err := curationRequestHash(req)
	if err != nil {
		return nil, err
	}

	var result *models.TaxonomyJob

	err = withTenantWritePoolTx(ctx, r.db, []string{req.TenantID}, func(transaction tenantWriteTx) error {
		run, err := lockActiveCuratedRun(ctx, transaction, req.TenantID)
		if err != nil {
			return err
		}

		replay, readErr := readClassificationJobRequest(ctx, transaction, req.TenantID, req.MutationID, requestHash)
		if readErr == nil {
			result = replay

			return nil
		}

		if !errors.Is(readErr, pgx.ErrNoRows) {
			return fmt.Errorf("read Refresh retry receipt: %w", readErr)
		}

		if err := requireCurationRevision(run, req.ExpectedRevision); err != nil {
			return err
		}

		var rootID uuid.UUID
		if err := transaction.QueryRow(ctx, `SELECT id FROM taxonomy_nodes WHERE run_id=$1 AND node_type='root' AND removed_at IS NULL`,
			run.ID).Scan(&rootID); err != nil {
			return fmt.Errorf("read live tree identity: %w", err)
		}

		if req.TreeID != rootID {
			return huberrors.NewConflictError("the live tree changed; reload before Refresh")
		}

		applied, err := scanTaxonomyContext(transaction.QueryRow(ctx, taxonomyContextSelect, req.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			applied = models.EmptyTaxonomyContext(req.TenantID)
		} else if err != nil {
			return fmt.Errorf("read Refresh context: %w", err)
		}

		existing, readErr := scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND kind='refresh'
 AND (state IN ('queued','running') OR (state='incomplete' AND reason='processing_budget'))`, req.TenantID))
		if readErr == nil {
			// A running Refresh survives curation by rebasing, but records it classified before an
			// edit never saw that edit. A new request after any edit since admission replaces it.
			var (
				sameVocabulary   bool
				admittedRevision int64
			)
			if err := transaction.QueryRow(ctx, `SELECT tree_hash=taxonomy_classification_tree_hash($3),
 COALESCE(admitted_tree_revision,tree_revision)
 FROM taxonomy_classification_jobs WHERE tenant_id=$1 AND id=$2`, req.TenantID, existing.ID, run.ID).
				Scan(&sameVocabulary, &admittedRevision); err != nil {
				return fmt.Errorf("compare Refresh vocabulary: %w", err)
			}

			sameSnapshot := sameVocabulary && existing.TreeID == rootID && existing.TreeRevision == run.CurationRevision &&
				admittedRevision == run.CurationRevision &&
				existing.Context.ConfigurationRevision == applied.ConfigurationRevision
			if sameSnapshot {
				sameSnapshot, err = reviewTaxonomyJobSnapshot(ctx, transaction, existing, run)
				if err != nil {
					return err
				}
			}

			if sameSnapshot {
				result = existing

				return recordClassificationJobRequest(ctx, transaction, taxonomyJobRequestReceipt{
					tenantID:    req.TenantID,
					requestID:   req.MutationID,
					jobID:       existing.ID,
					requestHash: requestHash,
					actorID:     req.ActorID,
					operation:   "refresh",
				})
			}

			if err := setClassificationJobTerminal(ctx, transaction, existing, "stale", "snapshot_changed"); err != nil {
				return err
			}
		} else if !errors.Is(readErr, pgx.ErrNoRows) {
			return fmt.Errorf("read active Refresh: %w", readErr)
		}

		result, err = r.createTaxonomyHistoryJob(ctx, transaction, run, taxonomyHistoryJobInput{
			treeID: rootID, kind: "refresh", actorID: req.ActorID, applied: applied,
		})
		if err != nil {
			return err
		}

		return recordClassificationJobRequest(ctx, transaction, taxonomyJobRequestReceipt{
			tenantID:    req.TenantID,
			requestID:   req.MutationID,
			jobID:       result.ID,
			requestHash: requestHash,
			actorID:     req.ActorID,
			operation:   "refresh",
		})
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}
