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

const (
	taxonomyAdmissionTimeout        = 5 * time.Second
	taxonomyHistoryAdmissionTimeout = 30 * time.Second
	taxonomyRetryDeferralTimeout    = time.Second
)

// TaxonomyDispatchRepository exposes only bounded scheduling identities to the operator sweep.
type TaxonomyDispatchRepository interface {
	ListRunnableClassificationJobs(ctx context.Context) ([]models.TaxonomyRunnableJob, error)
	ListIncomingClassificationTenants(ctx context.Context) ([]string, error)
	ListDueWeeklyClassificationTenants(ctx context.Context) ([]string, error)
	FindRunnableIncomingClassificationJob(ctx context.Context, tenantID string) (*models.TaxonomyRunnableJob, error)
	PrepareIncomingJob(ctx context.Context, tenantID string) (*models.TaxonomyJob, error)
	PrepareWeeklyJob(ctx context.Context, tenantID string) (*models.TaxonomyJob, error)
	DeferIncomingClassification(ctx context.Context, tenantID string, expectedRunID uuid.UUID, expectedGeneration int64) (time.Time, error)
	DeferWeeklyClassification(ctx context.Context, tenantID string, expectedRunID uuid.UUID) (time.Time, error)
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
	// Recover committed work before any admission can wait on a dataset or source lock.
	jobs, err := d.repository.ListRunnableClassificationJobs(ctx)
	if err != nil {
		return 0, fmt.Errorf("read durable taxonomy work: %w", err)
	}

	recovered, err := d.enqueue(ctx, jobs)
	if err != nil {
		return 0, err
	}

	tenants, err := d.repository.ListIncomingClassificationTenants(ctx)
	if err != nil {
		return recovered, fmt.Errorf("read incoming taxonomy candidates: %w", err)
	}

	for _, tenantID := range tenants {
		d.prepareIncoming(ctx, tenantID)
	}

	weekly, err := d.repository.ListDueWeeklyClassificationTenants(ctx)
	if err != nil {
		return recovered, fmt.Errorf("read weekly taxonomy candidates: %w", err)
	}

	for _, tenantID := range weekly {
		d.prepareWeekly(ctx, tenantID)
	}

	jobs, err = d.repository.ListRunnableClassificationJobs(ctx)
	if err != nil {
		return recovered, fmt.Errorf("read newly admitted taxonomy work: %w", err)
	}

	admitted, err := d.enqueue(ctx, jobs)

	return recovered + admitted, err
}

// DispatchTenant admits and schedules the next finite incoming batch after a dataset job finishes.
// The periodic sweep remains the crash-recovery path; this callback never scans another tenant.
func (d *TaxonomyClassificationDispatcher) DispatchTenant(ctx context.Context, tenantID string) (int, error) {
	if d.repository == nil || d.inserter == nil {
		return 0, ErrTaxonomyServiceNotConfigured
	}

	tenant, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return 0, err
	}

	d.prepareIncoming(ctx, tenant)

	job, err := d.repository.FindRunnableIncomingClassificationJob(ctx, tenant)
	if errors.Is(err, huberrors.ErrNotFound) {
		return 0, nil
	}

	if err != nil {
		return 0, fmt.Errorf("recover dataset incoming scheduling: %w", err)
	}

	return d.enqueue(ctx, []models.TaxonomyRunnableJob{*job})
}

type taxonomyAutomaticAdmission struct {
	kind       string
	prepare    func(context.Context, string) (*models.TaxonomyJob, error)
	deferRetry func(context.Context, string, uuid.UUID, int64) (time.Time, error)
}

func (d *TaxonomyClassificationDispatcher) prepareIncoming(ctx context.Context, tenantID string) {
	d.prepareAutomatic(ctx, tenantID, taxonomyAutomaticAdmission{
		kind: "incoming", prepare: d.repository.PrepareIncomingJob, deferRetry: d.repository.DeferIncomingClassification,
	})
}

func (d *TaxonomyClassificationDispatcher) prepareWeekly(ctx context.Context, tenantID string) {
	d.prepareAutomatic(ctx, tenantID, taxonomyAutomaticAdmission{
		kind: "weekly", prepare: d.repository.PrepareWeeklyJob,
		deferRetry: func(ctx context.Context, tenantID string, runID uuid.UUID, _ int64) (time.Time, error) {
			return d.repository.DeferWeeklyClassification(ctx, tenantID, runID)
		},
	})
}

func (d *TaxonomyClassificationDispatcher) prepareAutomatic(ctx context.Context, tenantID string,
	admission taxonomyAutomaticAdmission,
) {
	timeout := taxonomyAdmissionTimeout
	if admission.kind == "weekly" {
		timeout = taxonomyHistoryAdmissionTimeout
	}

	admissionCtx, cancel := context.WithTimeout(ctx, timeout)
	_, err := admission.prepare(admissionCtx, tenantID)

	cancel()

	if err != nil {
		if errors.Is(err, huberrors.ErrTenantWriteConflict) || errors.Is(err, huberrors.ErrConflict) {
			return
		}

		var snapshot *huberrors.TaxonomyAdmissionError
		if !errors.As(err, &snapshot) {
			slog.ErrorContext(ctx, "taxonomy automatic admission failed before a snapshot was observed",
				"tenant_id", tenantID, "kind", admission.kind, "category", "admission_unavailable")

			return
		}

		retryCtx, retryCancel := context.WithTimeout(context.WithoutCancel(ctx), taxonomyRetryDeferralTimeout)
		next, retryErr := admission.deferRetry(retryCtx, tenantID, snapshot.RunID, snapshot.Generation)

		retryCancel()

		if retryErr != nil {
			slog.ErrorContext(ctx, "taxonomy automatic admission retry could not be saved",
				"tenant_id", tenantID, "kind", admission.kind, "run_id", snapshot.RunID, "category", "retry_state_unavailable")
		} else if !next.IsZero() {
			slog.WarnContext(ctx, "taxonomy automatic admission deferred",
				"tenant_id", tenantID, "kind", admission.kind, "run_id", snapshot.RunID, "category", "snapshot_unavailable", "next_attempt_at", next)
		}
		// One dataset's failure must not block other admissions or recovery of committed jobs.
		return
	}
}

func (d *TaxonomyClassificationDispatcher) enqueue(ctx context.Context, jobs []models.TaxonomyRunnableJob) (int, error) {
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
