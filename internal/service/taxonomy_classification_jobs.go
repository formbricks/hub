package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// TaxonomyOrganizationPolicy checks current organization opt-in before a batch reserves work.
type TaxonomyOrganizationPolicy func(context.Context, string) (bool, error)

// ErrTaxonomyOrganizationAIPaused leaves durable work untouched until policy is available and enabled.
var ErrTaxonomyOrganizationAIPaused = errors.New("organization AI is paused or its policy is unavailable")

// TaxonomyComputeClient is the authenticated, validated classification and discovery transport.
type TaxonomyComputeClient interface {
	ClassifyAnswers(ctx context.Context, input models.TaxonomyClassifyRequest) (*models.TaxonomyClassifyResponse, error)
	DiscoverTopics(ctx context.Context, input models.TaxonomyDiscoverRequest) (*models.TaxonomyDiscoverResponse, error)
}

// TaxonomyClassificationJobs processes a finite batch outside a database transaction.
type TaxonomyClassificationJobs struct {
	repository         TaxonomyClassificationJobRepository
	compute            TaxonomyComputeClient
	organizationPolicy TaxonomyOrganizationPolicy
}

// TaxonomyClassificationJobRepository owns the source guards, leases and publication transaction.
type TaxonomyClassificationJobRepository interface {
	ClaimDiscoveryBatch(ctx context.Context, tenantID string, jobID uuid.UUID) (*models.TaxonomyDiscoveryBatch, error)
	CheckpointDiscoveryBatch(ctx context.Context, batch models.TaxonomyDiscoveryBatch,
		response models.TaxonomyDiscoverResponse) (bool, error)
	ClaimClassificationBatch(ctx context.Context, tenantID string, jobID uuid.UUID) (*models.TaxonomyClassificationBatch, error)
	CheckpointClassificationBatch(ctx context.Context, batch models.TaxonomyClassificationBatch,
		results []models.TaxonomyClassifyRecordResult) (bool, error)
	FinalizeClassificationJob(ctx context.Context, tenantID string, jobID uuid.UUID) (bool, error)
}

// NewTaxonomyClassificationJobs connects durable work to compute.
func NewTaxonomyClassificationJobs(repository TaxonomyClassificationJobRepository,
	compute TaxonomyComputeClient, organizationPolicy TaxonomyOrganizationPolicy,
) *TaxonomyClassificationJobs {
	return &TaxonomyClassificationJobs{repository: repository, compute: compute, organizationPolicy: organizationPolicy}
}

// ProcessBatch checkpoints one bounded batch, then publishes finalized per-record outcomes.
func (s *TaxonomyClassificationJobs) ProcessBatch(ctx context.Context, tenantID string, jobID uuid.UUID) (bool, error) {
	tenant, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return false, err
	}

	if s.repository == nil || s.compute == nil {
		return false, ErrTaxonomyServiceNotConfigured
	}

	if s.organizationPolicy == nil {
		return false, ErrTaxonomyOrganizationAIPaused
	}

	allowed, policyErr := s.organizationPolicy(ctx, tenant)
	if policyErr != nil {
		slog.WarnContext(ctx, "taxonomy organization policy unavailable; compute is paused", "tenant_id", tenant, "reason", "policy_unavailable")

		return false, ErrTaxonomyOrganizationAIPaused
	}

	if !allowed {
		return false, ErrTaxonomyOrganizationAIPaused
	}

	discovery, err := s.repository.ClaimDiscoveryBatch(ctx, tenant, jobID)
	if err != nil {
		return false, fmt.Errorf("claim discovery work: %w", err)
	}

	if discovery != nil {
		return s.processDiscovery(ctx, *discovery)
	}

	batch, err := s.repository.ClaimClassificationBatch(ctx, tenant, jobID)
	if err != nil {
		return false, classificationWorkError("claim classification work", err)
	}

	if batch == nil {
		return true, nil
	}

	response, computeErr := s.compute.ClassifyAnswers(ctx, batch.Request)

	var results []models.TaxonomyClassifyRecordResult
	if computeErr == nil && response != nil {
		results = response.Records
	} else {
		status, reason := models.TaxonomyClassifyFailed, "provider_unavailable"
		if errors.Is(computeErr, ErrTaxonomyComputeInvalidResponse) {
			reason = "invalid_output"
		}

		if errors.Is(computeErr, ErrTaxonomyComputeInputLimit) || errors.Is(computeErr, ErrTaxonomyComputeInvalidInput) {
			status, reason = models.TaxonomyClassifyUnsupported, "processing_limit"
		}

		for _, record := range batch.Request.Records {
			results = append(results, models.TaxonomyClassifyRecordResult{
				ID: record.ID, SourceHash: record.SourceHash, Status: status, Reason: &reason,
				Assignments: []models.TaxonomyClassifyAssignment{}, Usage: map[string]int64{},
			})
		}
	}

	checkpointCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taxonomyCheckpointTimeout)
	defer cancel()

	finished, err := s.repository.CheckpointClassificationBatch(checkpointCtx, *batch, results)

	cancel()

	if err != nil {
		return false, fmt.Errorf("checkpoint classification work: %w", err)
	}

	if !finished && ctx.Err() == nil {
		finished, err = s.repository.FinalizeClassificationJob(ctx, tenant, jobID)
		if err != nil {
			return false, classificationWorkError("finalize classification work", err)
		}
	}

	if !finished && ctx.Err() == nil {
		transient := computeErr != nil &&
			!errors.Is(computeErr,
				ErrTaxonomyComputeInvalidResponse) &&
			!errors.Is(computeErr,
				ErrTaxonomyComputeInvalidInput) &&
			!errors.Is(computeErr,
				ErrTaxonomyComputeInputLimit)
		for _, result := range results {
			transient = transient ||
				(result.Reason != nil &&
					(*result.Reason == "provider_unavailable" ||
						*result.Reason == "retrieval_unavailable"))
		}

		if transient {
			return false, newTaxonomyComputeRetryError(batch.Attempt)
		}
	}

	return finished, nil
}

// The checkpoint is already durable. A publication deadline yields for recovery without
// spending a River failure attempt or dispatching completed originals to the provider again.
func classificationWorkError(operation string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return huberrors.NewConflictError("classification publication deferred until the next worker window")
	}

	return fmt.Errorf("%s: %w", operation, err)
}
