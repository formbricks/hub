package service

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// TaxonomyJobsRepository is the durable tenant-owned job boundary.
type TaxonomyJobsRepository interface {
	CreateRefresh(ctx context.Context, request models.CreateTaxonomyRefreshRequest) (*models.TaxonomyJob, error)
	ResumeJob(ctx context.Context, jobID uuid.UUID, request models.ResumeTaxonomyJobRequest) (*models.TaxonomyJob, error)
	GetJob(ctx context.Context, tenantID string, jobID uuid.UUID) (*models.TaxonomyJob, error)
	GetWeeklyAdditions(ctx context.Context, query models.TaxonomyWeeklyAdditionsQuery) (*models.TaxonomyWeeklyAdditions, error)
}

// TaxonomyJobsService validates durable work without probing provider availability.
type TaxonomyJobsService struct {
	repo       TaxonomyJobsRepository
	configured bool
}

// NewTaxonomyJobsService keeps readback available when compute is temporarily unavailable.
func NewTaxonomyJobsService(repo TaxonomyJobsRepository, configured bool) *TaxonomyJobsService {
	return &TaxonomyJobsService{repo: repo, configured: configured}
}

// CreateRefresh accepts work only for the explicitly reviewed live tree.
func (s *TaxonomyJobsService) CreateRefresh(ctx context.Context, req models.CreateTaxonomyRefreshRequest) (*models.TaxonomyJob, error) {
	if !s.configured || s.repo == nil {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	tenant, err := normalizeRequiredTenantIDValue(req.TenantID)
	if err != nil {
		return nil, err
	}

	req.TenantID = tenant
	if req.TreeID == uuid.Nil || req.MutationID == uuid.Nil || req.ExpectedRevision < 1 ||
		strings.TrimSpace(req.ActorID) == "" || !utf8.ValidString(req.ActorID) ||
		utf8.RuneCountInString(req.ActorID) > models.TaxonomyClassifyIdentityChars || strings.ContainsRune(req.ActorID, 0) {
		return nil, huberrors.NewValidationError("refresh", "a tree, actor, positive revision and request ID are required")
	}

	job, err := s.repo.CreateRefresh(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("queue taxonomy Refresh: %w", err)
	}

	return job, nil
}

// GetJob requires the tenant even when a caller knows the job UUID.
func (s *TaxonomyJobsService) GetJob(ctx context.Context, tenantID string, id uuid.UUID) (*models.TaxonomyJob, error) {
	tenant, err := normalizeRequiredTenantIDValue(tenantID)
	if err != nil {
		return nil, err
	}

	if id == uuid.Nil {
		return nil, huberrors.NewValidationError("job_id", "a job ID is required")
	}

	if s.repo == nil {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	job, err := s.repo.GetJob(ctx, tenant, id)
	if err != nil {
		return nil, fmt.Errorf("read taxonomy job: %w", err)
	}

	return job, nil
}

// GetWeeklyAdditions requires dataset scope even when continuing a known publication.
func (s *TaxonomyJobsService) GetWeeklyAdditions(ctx context.Context,
	query models.TaxonomyWeeklyAdditionsQuery,
) (*models.TaxonomyWeeklyAdditions, error) {
	tenant, err := normalizeRequiredTenantIDValue(query.TenantID)
	if err != nil {
		return nil, err
	}

	query.TenantID = tenant
	if query.Limit < 1 || query.Limit > 100 || (query.After != uuid.Nil && query.JobID == uuid.Nil) {
		return nil, huberrors.NewValidationError("weekly_additions", "use a page size from 1 to 100 and the publication ID when continuing")
	}

	if s.repo == nil {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	result, err := s.repo.GetWeeklyAdditions(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("read weekly topic additions: %w", err)
	}

	return result, nil
}
