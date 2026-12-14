package service

import (
	"context"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

// TaxonomyGenerationJobs admits the private initial snapshot to the existing durable worker.
type TaxonomyGenerationJobs interface {
	CreateInitialGeneration(ctx context.Context, input models.InitialTaxonomyGenerationInput) (*models.TaxonomyJob, bool, error)
}

func (s *TaxonomyService) startInitialGeneration(ctx context.Context, scope models.TaxonomyScope,
	actorID, fieldLabel *string,
) (*models.CreateTaxonomyRunResponse, error) {
	if s.generationJobs == nil {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	actor := "api-request"
	if actorID != nil {
		actor = *actorID
	}

	job, created, err := s.generationJobs.CreateInitialGeneration(ctx, models.InitialTaxonomyGenerationInput{
		TenantID: scope.TenantID, ActorID: actor, FieldLabel: fieldLabel,
		EmbeddingModel: s.embeddingModel, MinimumAnswerCount: s.minimumAnswerCount,
	})
	if err != nil {
		return nil, fmt.Errorf("admit initial topic generation: %w", err)
	}

	run, err := s.repo.GetRunForTenant(ctx, job.RunID, scope.TenantID)
	if err != nil {
		return nil, fmt.Errorf("read admitted initial generation: %w", err)
	}

	if created {
		s.recordStarted(ctx, run)
	}

	return &models.CreateTaxonomyRunResponse{Run: *run, InProgress: !created}, nil
}
