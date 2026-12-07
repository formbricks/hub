package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

// TaxonomyComputeClient is the authenticated, validated classification and discovery transport.
type TaxonomyComputeClient interface {
	ClassifyAnswers(ctx context.Context, input models.TaxonomyClassifyRequest) (*models.TaxonomyClassifyResponse, error)
	DiscoverTopics(ctx context.Context, input models.TaxonomyDiscoverRequest) (*models.TaxonomyDiscoverResponse, error)
}

// TaxonomyClassificationJobs processes a finite batch outside a database transaction.
type TaxonomyClassificationJobs struct {
	repository TaxonomyClassificationJobRepository
	compute    TaxonomyComputeClient
}

// TaxonomyClassificationJobRepository owns the source guards, leases and publication transaction.
type TaxonomyClassificationJobRepository interface {
	ClaimDiscoveryBatch(ctx context.Context, tenantID string, jobID uuid.UUID) (*models.TaxonomyDiscoveryBatch, error)
	CheckpointDiscoveryBatch(ctx context.Context, batch models.TaxonomyDiscoveryBatch,
		response models.TaxonomyDiscoverResponse) (bool, error)
	ClaimClassificationBatch(ctx context.Context, tenantID string, jobID uuid.UUID) (*models.TaxonomyClassificationBatch, error)
	CheckpointClassificationBatch(ctx context.Context, batch models.TaxonomyClassificationBatch,
		results []models.TaxonomyClassifyRecordResult) (bool, error)
}

// NewTaxonomyClassificationJobs connects durable work to compute.
func NewTaxonomyClassificationJobs(repository TaxonomyClassificationJobRepository,
	compute TaxonomyComputeClient,
) *TaxonomyClassificationJobs {
	return &TaxonomyClassificationJobs{repository: repository, compute: compute}
}

// ProcessBatch checkpoints one bounded batch and publishes only a complete job.
func (s *TaxonomyClassificationJobs) ProcessBatch(ctx context.Context, tenantID string, jobID uuid.UUID) (bool, error) {
	tenant, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return false, err
	}

	if s.repository == nil || s.compute == nil {
		return false, ErrTaxonomyServiceNotConfigured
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
		return false, fmt.Errorf("claim classification work: %w", err)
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

	finished, err := s.repository.CheckpointClassificationBatch(ctx, *batch, results)
	if err != nil {
		return false, fmt.Errorf("checkpoint classification work: %w", err)
	}

	return finished, nil
}
