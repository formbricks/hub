package workers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/service"
)

const (
	taxonomyBatchTimeout = 170 * time.Second
	taxonomyBusySnooze   = 2 * time.Second
	taxonomyPolicySnooze = 30 * time.Second
)

// TaxonomyBatchProcessor re-reads the receiving tenant and every guarded snapshot before publishing.
type TaxonomyBatchProcessor interface {
	ProcessBatch(ctx context.Context, tenantID string, jobID uuid.UUID) (bool, error)
}

// TaxonomyClassificationWorker yields between batches so another dataset or incoming job can run.
type TaxonomyClassificationWorker struct {
	river.WorkerDefaults[service.TaxonomyClassificationArgs]

	processor  TaxonomyBatchProcessor
	dispatcher TaxonomyTenantDispatcher
}

// NewTaxonomyClassificationWorker registers the durable batch boundary.
func NewTaxonomyClassificationWorker(processor TaxonomyBatchProcessor, dispatcher TaxonomyTenantDispatcher) *TaxonomyClassificationWorker {
	return &TaxonomyClassificationWorker{processor: processor, dispatcher: dispatcher}
}

// Timeout exceeds the compute deadline but remains inside the batch lease.
func (w *TaxonomyClassificationWorker) Timeout(*river.Job[service.TaxonomyClassificationArgs]) time.Duration {
	return taxonomyBatchTimeout
}

// Work never carries raw original text or business context through the River queue.
func (w *TaxonomyClassificationWorker) Work(ctx context.Context, job *river.Job[service.TaxonomyClassificationArgs]) error {
	ctx, cancel := context.WithTimeout(ctx, taxonomyBatchTimeout)
	defer cancel()

	finished, err := w.processor.ProcessBatch(ctx, job.Args.TenantID, job.Args.JobID)

	if retry, ok := errors.AsType[*service.TaxonomyComputeRetryError](err); ok {
		return river.JobSnooze(retry.After) //nolint:wrapcheck // River must receive the snooze sentinel unwrapped
	}

	if errors.Is(err, service.ErrTaxonomyOrganizationAIPaused) {
		return river.JobSnooze(taxonomyPolicySnooze) //nolint:wrapcheck // A policy pause never consumes River failure attempts.
	}

	if errors.Is(err, huberrors.ErrConflict) {
		return river.JobSnooze(taxonomyBusySnooze) //nolint:wrapcheck // River consumes the snooze sentinel directly.
	}

	if err != nil {
		return fmt.Errorf("run taxonomy batch: %w", err)
	}

	if !finished {
		return river.JobSnooze(time.Second) //nolint:wrapcheck // River consumes the snooze sentinel directly.
	}

	if _, err := w.dispatcher.DispatchTenant(ctx, job.Args.TenantID); err != nil {
		return fmt.Errorf("continue dataset incoming work: %w", err)
	}

	return nil
}

// TaxonomyTenantDispatcher schedules only a receiving dataset after completed work.
type TaxonomyTenantDispatcher interface {
	DispatchTenant(ctx context.Context, tenantID string) (int, error)
}

// TaxonomyJobDispatcher scans durable job identities, never original answers or business documents.
type TaxonomyJobDispatcher interface {
	TaxonomyTenantDispatcher
	Sweep(ctx context.Context) (int, error)
}

// TaxonomyDispatchWorker repairs scheduling lost to an API or worker restart.
type TaxonomyDispatchWorker struct {
	river.WorkerDefaults[service.TaxonomyDispatchArgs]

	dispatcher TaxonomyJobDispatcher
}

// NewTaxonomyDispatchWorker creates the metadata recovery worker.
func NewTaxonomyDispatchWorker(dispatcher TaxonomyJobDispatcher) *TaxonomyDispatchWorker {
	return &TaxonomyDispatchWorker{dispatcher: dispatcher}
}

// Timeout bounds a metadata sweep independently of provider availability.
func (w *TaxonomyDispatchWorker) Timeout(*river.Job[service.TaxonomyDispatchArgs]) time.Duration {
	return time.Minute
}

// Work inserts only tenant/job identities onto the classification queue.
func (w *TaxonomyDispatchWorker) Work(ctx context.Context, _ *river.Job[service.TaxonomyDispatchArgs]) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	if _, err := w.dispatcher.Sweep(ctx); err != nil {
		return fmt.Errorf("dispatch taxonomy jobs: %w", err)
	}

	return nil
}
