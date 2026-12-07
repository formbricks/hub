package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

// TaxonomyAnswerClassifier is the authenticated, validated compute transport.
type TaxonomyAnswerClassifier interface {
	ClassifyAnswers(ctx context.Context, input models.TaxonomyClassifyRequest) (*models.TaxonomyClassifyResponse, error)
}

// TaxonomyClassificationJobs processes a finite batch outside a database transaction.
type TaxonomyClassificationJobs struct {
	repository TaxonomyClassificationJobRepository
	classifier TaxonomyAnswerClassifier
}

// TaxonomyClassificationJobRepository owns the source guards, leases and publication transaction.
type TaxonomyClassificationJobRepository interface {
	ClaimClassificationBatch(ctx context.Context, tenantID string, jobID uuid.UUID) (*models.TaxonomyClassificationBatch, error)
	CheckpointClassificationBatch(ctx context.Context, batch models.TaxonomyClassificationBatch,
		results []models.TaxonomyClassifyRecordResult) (bool, error)
}

// NewTaxonomyClassificationJobs connects durable work to compute.
func NewTaxonomyClassificationJobs(repository TaxonomyClassificationJobRepository,
	classifier TaxonomyAnswerClassifier,
) *TaxonomyClassificationJobs {
	return &TaxonomyClassificationJobs{repository: repository, classifier: classifier}
}

// ProcessBatch checkpoints one bounded batch and publishes only a complete job.
func (s *TaxonomyClassificationJobs) ProcessBatch(ctx context.Context, tenantID string, jobID uuid.UUID) (bool, error) {
	tenant, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return false, err
	}

	if s.repository == nil || s.classifier == nil {
		return false, ErrTaxonomyServiceNotConfigured
	}

	batch, err := s.repository.ClaimClassificationBatch(ctx, tenant, jobID)
	if err != nil {
		return false, fmt.Errorf("claim classification work: %w", err)
	}

	if batch == nil {
		return true, nil
	}

	response, computeErr := s.classifier.ClassifyAnswers(ctx, batch.Request)

	var results []models.TaxonomyClassifyRecordResult
	if computeErr == nil && response != nil {
		results = response.Records
	} else {
		status, reason := models.TaxonomyClassifyFailed, "provider_unavailable"
		if errors.Is(computeErr, ErrTaxonomyClassificationInputLimit) {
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
