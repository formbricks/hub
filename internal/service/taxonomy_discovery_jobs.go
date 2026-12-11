package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

func (s *TaxonomyClassificationJobs) processDiscovery(ctx context.Context,
	batch models.TaxonomyDiscoveryBatch,
) (bool, error) {
	response, computeErr := s.compute.DiscoverTopics(ctx, batch.Request)
	if computeErr != nil || response == nil {
		status, reason := models.TaxonomyClassifyFailed, "provider_unavailable"
		if errors.Is(computeErr, ErrTaxonomyComputeInvalidResponse) {
			reason = "invalid_output"
		}

		if errors.Is(computeErr, ErrTaxonomyComputeInputLimit) || errors.Is(computeErr, ErrTaxonomyComputeInvalidInput) {
			status, reason = models.TaxonomyClassifyUnsupported, "processing_limit"
		}

		response = &models.TaxonomyDiscoverResponse{
			TenantID: batch.Request.TenantID, JobID: batch.Request.JobID,
			TreeID: batch.Request.TreeID, TreeRevision: batch.Request.TreeRevision,
			Context: models.TaxonomyClassifyAppliedContext{
				GraphID:  batch.Request.Context.GraphID,
				Revision: batch.Request.Context.Revision,
			},
			Status: status, Reason: &reason, Candidates: []models.TaxonomyDiscoveryCandidate{}, Usage: map[string]int64{},
		}
	}

	checkpointCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taxonomyCheckpointTimeout)
	defer cancel()

	finished, err := s.repository.CheckpointDiscoveryBatch(checkpointCtx, batch, *response)
	if err != nil {
		return false, fmt.Errorf("checkpoint discovery work: %w", err)
	}

	if !finished && ctx.Err() == nil && response.Reason != nil && *response.Reason == "provider_unavailable" {
		return false, newTaxonomyComputeRetryError(batch.Attempt)
	}

	return finished, nil
}
