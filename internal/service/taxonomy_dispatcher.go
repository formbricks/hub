package service

import (
	"context"
	"fmt"

	"github.com/riverqueue/river"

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
