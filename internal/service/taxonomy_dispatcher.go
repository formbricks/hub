package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// TaxonomyClassificationDispatcher recovers durable work independently of API process lifetime.
type TaxonomyClassificationDispatcher struct {
	repository TaxonomyDispatchRepository
	inserter   RiverBatchInserter
}

// TaxonomyDispatchRepository exposes only bounded scheduling identities to the operator sweep.
type TaxonomyDispatchRepository interface {
	ListRunnableClassificationJobs(ctx context.Context) ([]models.TaxonomyRunnableJob, error)
	ListIncomingClassificationTenants(ctx context.Context) ([]string, error)
	PrepareIncomingJob(ctx context.Context, tenantID string) (*models.TaxonomyJob, error)
	DeferIncomingClassification(ctx context.Context, tenantID string, expectedRunID uuid.UUID) (time.Time, error)
}

// NewTaxonomyClassificationDispatcher creates the worker's level-triggered scheduling boundary.
func NewTaxonomyClassificationDispatcher(repository TaxonomyDispatchRepository,
	inserter RiverBatchInserter,
) *TaxonomyClassificationDispatcher {
	return &TaxonomyClassificationDispatcher{repository: repository, inserter: inserter}
}

// SetInserter completes wiring before the River client starts any workers.
func (d *TaxonomyClassificationDispatcher) SetInserter(inserter RiverBatchInserter) {
	d.inserter = inserter
}

// Sweep schedules bounded tenant-scoped jobs from durable pending metadata.
func (d *TaxonomyClassificationDispatcher) Sweep(ctx context.Context) (int, error) {
	if d.repository == nil || d.inserter == nil {
		return 0, ErrTaxonomyServiceNotConfigured
	}

	tenants, err := d.repository.ListIncomingClassificationTenants(ctx)
	if err != nil {
		return 0, fmt.Errorf("read incoming taxonomy candidates: %w", err)
	}

	for _, tenantID := range tenants {
		if _, err := d.repository.PrepareIncomingJob(ctx, tenantID); err != nil {
			if errors.Is(err, huberrors.ErrTenantWriteConflict) || errors.Is(err, huberrors.ErrConflict) {
				continue
			}

			var snapshot *huberrors.TaxonomyAdmissionError
			if !errors.As(err, &snapshot) {
				slog.ErrorContext(ctx, "taxonomy incoming admission failed before a snapshot was observed",
					"tenant_id", tenantID, "category", "admission_unavailable")

				continue
			}

			next, retryErr := d.repository.DeferIncomingClassification(ctx, tenantID, snapshot.RunID)
			if retryErr != nil {
				slog.ErrorContext(ctx, "taxonomy incoming admission retry could not be saved",
					"tenant_id", tenantID, "run_id", snapshot.RunID, "category", "retry_state_unavailable")
			} else if !next.IsZero() {
				slog.WarnContext(ctx, "taxonomy incoming admission deferred",
					"tenant_id", tenantID, "run_id", snapshot.RunID, "category", "snapshot_unavailable", "next_attempt_at", next)
			}
			// One dataset's failure must not block other admissions or recovery of committed jobs.
			continue
		}
	}

	jobs, err := d.repository.ListRunnableClassificationJobs(ctx)
	if err != nil {
		return 0, fmt.Errorf("read durable taxonomy work: %w", err)
	}

	if len(jobs) == 0 {
		return 0, nil
	}

	params := make([]river.InsertManyParams, 0, len(jobs))
	for _, job := range jobs {
		args := TaxonomyClassificationArgs{TenantID: job.TenantID, JobID: job.ID}
		opts := args.InsertOpts()
		params = append(params, river.InsertManyParams{Args: args, InsertOpts: &opts})
	}

	results, err := d.inserter.InsertMany(ctx, params)
	if err != nil {
		return 0, fmt.Errorf("schedule durable taxonomy batches: %w", err)
	}

	inserted := 0

	for _, result := range results {
		if result != nil && !result.UniqueSkippedAsDuplicate {
			inserted++
		}
	}

	return inserted, nil
}
