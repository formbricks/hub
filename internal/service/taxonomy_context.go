package service

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// GetAppliedContext reads the last successful tenant configuration.
func (s *TaxonomyService) GetAppliedContext(ctx context.Context, tenantID string) (*models.TaxonomyAppliedContext, error) {
	tenant, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return nil, err
	}

	result, err := s.repo.GetAppliedContext(ctx, tenant)
	if err != nil {
		return nil, fmt.Errorf("get applied context: %w", err)
	}

	return result, nil
}

// ApplyContext validates the delivery identity before atomically publishing its complete content.
func (s *TaxonomyService) ApplyContext(
	ctx context.Context, input models.ApplyTaxonomyContextRequest,
) (*models.TaxonomyAppliedContext, error) {
	tenant, err := normalizeRequiredTenantIDValue(input.TenantID)
	if err != nil {
		return nil, err
	}

	input.TenantID = tenant
	if strings.TrimSpace(input.GraphID) == "" || utf8.RuneCountInString(input.GraphID) > 255 || strings.ContainsRune(input.GraphID, 0) ||
		input.ConfigurationRevision < 1 || input.ConfigurationRevision > models.TaxonomyContextMaxRevision ||
		input.GraphRevision < 1 || input.GraphRevision > models.TaxonomyContextMaxRevision {
		return nil, huberrors.NewValidationError("context", "a graph identity and positive configuration and graph revisions are required")
	}

	result, err := s.repo.ApplyContext(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("apply context: %w", err)
	}

	return result, nil
}
