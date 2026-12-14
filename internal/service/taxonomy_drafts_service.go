package service

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// TaxonomyDraftsRepository owns private generation, decisions and atomic routing.
type TaxonomyDraftsRepository interface {
	GetCurrentDraftReview(ctx context.Context, tenantID string) (*models.TaxonomyDraftReview, error)
	CreateDraft(ctx context.Context, input models.CreateTaxonomyDraftInput) (*models.TaxonomyDraft, error)
	GetDraftReview(ctx context.Context, tenantID string, id uuid.UUID) (*models.TaxonomyDraftReview, error)
	ApplyDraft(ctx context.Context, id uuid.UUID, request models.TaxonomyDraftActionRequest) (*models.TaxonomyDraft, error)
	DiscardDraft(ctx context.Context, id uuid.UUID, request models.TaxonomyDraftActionRequest) (*models.TaxonomyDraft, error)
}

// NewTaxonomyDraftsServiceParams supplies storage, compute availability and the admission threshold.
type NewTaxonomyDraftsServiceParams struct {
	Repo               TaxonomyDraftsRepository
	Configured         bool
	MinimumAnswerCount int
}

// TaxonomyDraftsService keeps review and Discard available when compute is disabled.
type TaxonomyDraftsService struct {
	repo               TaxonomyDraftsRepository
	configured         bool
	minimumAnswerCount int
}

// NewTaxonomyDraftsService creates the trusted application draft service.
func NewTaxonomyDraftsService(params NewTaxonomyDraftsServiceParams) *TaxonomyDraftsService {
	minimum := params.MinimumAnswerCount
	if minimum <= 0 {
		minimum = defaultMinimumTaxonomyAnswerCount
	}

	return &TaxonomyDraftsService{repo: params.Repo, configured: params.Configured, minimumAnswerCount: minimum}
}

// CreateDraft admits private generation when compute is configured.
func (s *TaxonomyDraftsService) CreateDraft(ctx context.Context, request models.CreateTaxonomyDraftRequest) (*models.TaxonomyDraft, error) {
	if s.repo == nil || !s.configured {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	tenant, err := normalizeRequiredTenantIDValue(request.TenantID)
	if err != nil {
		return nil, err
	}

	request.TenantID = tenant

	draft, err := s.repo.CreateDraft(ctx, models.CreateTaxonomyDraftInput{Request: request, MinimumAnswerCount: s.minimumAnswerCount})
	if err != nil {
		return nil, fmt.Errorf("create application draft: %w", err)
	}

	return draft, nil
}

// GetDraftReview reads tenant-owned private progress without requiring compute.
func (s *TaxonomyDraftsService) GetDraftReview(ctx context.Context, tenantID string, id uuid.UUID) (*models.TaxonomyDraftReview, error) {
	if s.repo == nil {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	tenant, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return nil, err
	}

	if id == uuid.Nil {
		return nil, huberrors.NewValidationError("draft_id", "a draft ID is required")
	}

	review, err := s.repo.GetDraftReview(ctx, tenant, id)
	if err != nil {
		return nil, fmt.Errorf("read application draft: %w", err)
	}

	return review, nil
}

// ApplyDraft queues a fresh finite catch-up before publication.
func (s *TaxonomyDraftsService) ApplyDraft(
	ctx context.Context, id uuid.UUID, request models.TaxonomyDraftActionRequest,
) (*models.TaxonomyDraft, error) {
	if s.repo == nil || !s.configured {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	tenant, err := normalizeRequiredTenantIDValue(request.TenantID)
	if err != nil {
		return nil, err
	}

	request.TenantID = tenant

	draft, err := s.repo.ApplyDraft(ctx, id, request)
	if err != nil {
		return nil, fmt.Errorf("apply application draft: %w", err)
	}

	return draft, nil
}

// DiscardDraft cancels private work without requiring compute.
func (s *TaxonomyDraftsService) DiscardDraft(
	ctx context.Context, id uuid.UUID, request models.TaxonomyDraftActionRequest,
) (*models.TaxonomyDraft, error) {
	if s.repo == nil {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	tenant, err := normalizeRequiredTenantIDValue(request.TenantID)
	if err != nil {
		return nil, err
	}

	request.TenantID = tenant

	draft, err := s.repo.DiscardDraft(ctx, id, request)
	if err != nil {
		return nil, fmt.Errorf("discard application draft: %w", err)
	}

	return draft, nil
}

// GetCurrentDraftReview recovers review after navigation without requiring compute or a saved browser ID.
func (s *TaxonomyDraftsService) GetCurrentDraftReview(ctx context.Context, tenantID string) (*models.TaxonomyDraftReview, error) {
	if s.repo == nil {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	tenant, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return nil, err
	}

	review, err := s.repo.GetCurrentDraftReview(ctx, tenant)
	if err != nil {
		return nil, fmt.Errorf("read current application draft: %w", err)
	}

	return review, nil
}
