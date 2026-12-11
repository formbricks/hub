package service

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// ResumeJob authorizes an explicit new window, never an automatic retry loop.
func (s *TaxonomyJobsService) ResumeJob(ctx context.Context, jobID uuid.UUID,
	request models.ResumeTaxonomyJobRequest,
) (*models.TaxonomyJob, error) {
	if !s.configured || s.repo == nil {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	if jobID == uuid.Nil {
		return nil, huberrors.NewValidationError("job_id", "a job UUID is required")
	}

	if err := normalizeCurationCommand(&request); err != nil {
		return nil, err
	}

	result, err := s.repo.ResumeJob(ctx, jobID, request)
	if err != nil {
		return nil, fmt.Errorf("resume taxonomy processing: %w", err)
	}

	return result, nil
}
