package service

import (
	"context"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// TaxonomyEmbeddingService reuses the deployment's embedding provider and usage recorder.
type TaxonomyEmbeddingService struct {
	organizationPolicy TaxonomyOrganizationPolicy
	jobs               TaxonomyJobsRepository
	client             EmbeddingClient
	model              string
}

// NewTaxonomyEmbeddingService never creates a second provider configuration.
func NewTaxonomyEmbeddingService(jobs TaxonomyJobsRepository,
	client EmbeddingClient, model string, policy TaxonomyOrganizationPolicy,
) *TaxonomyEmbeddingService {
	return &TaxonomyEmbeddingService{organizationPolicy: policy, jobs: jobs, client: client, model: model}
}

// EmbedClassificationTexts performs no provider I/O until tenant and running job checks pass.
func (s *TaxonomyEmbeddingService) EmbedClassificationTexts(ctx context.Context,
	req models.TaxonomyEmbeddingRequest,
) (*models.TaxonomyEmbeddingResponse, error) {
	if s.client == nil || s.jobs == nil || s.model == "" {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	tenant, err := normalizeRequiredTenantIDValue(req.TenantID)
	if err != nil {
		return nil, err
	}

	if req.JobID == uuid.Nil || req.TreeID == uuid.Nil || req.TreeRevision < 1 ||
		len(req.Texts) == 0 || len(req.Texts) > 64 || (req.Query && len(req.Texts) != 1) {
		return nil, huberrors.NewValidationError("embeddings", "a job snapshot and one to 64 texts are required; query accepts one text")
	}

	for _, text := range req.Texts {
		if !utf8.ValidString(text) || strings.TrimSpace(text) == "" || len(text) > 40_000 || strings.ContainsRune(text, 0) {
			return nil, huberrors.NewValidationError("texts", "redacted embedding inputs must be nonempty UTF-8 and at most 40000 bytes")
		}
	}

	job, err := s.jobs.GetJob(ctx, tenant, req.JobID)
	if err != nil {
		return nil, fmt.Errorf("read retrieval classification job: %w", err)
	}

	// Accepted discovery additions share one staged publication revision. This is server-owned
	// progress, not an arbitrary revision supplied by the callback.
	dispatchedRevision := job.TreeRevision
	if job.DiscoveryCandidateCount > 0 {
		dispatchedRevision++
	}

	if job.State != "running" || job.TreeID != req.TreeID || dispatchedRevision != req.TreeRevision {
		return nil, huberrors.NewConflictError("classification job is not running against the requested tree")
	}

	if err := requireTaxonomyOrganizationAI(ctx, s.organizationPolicy, tenant); err != nil {
		return nil, err
	}

	var vectors [][]float32
	if batch, ok := s.client.(BatchEmbeddingClient); ok && !req.Query {
		vectors, err = batch.CreateEmbeddings(ctx, req.Texts)
	} else {
		for _, text := range req.Texts {
			var vector []float32
			if req.Query {
				vector, err = s.client.CreateEmbeddingForQuery(ctx, text)
			} else {
				vector, err = s.client.CreateEmbedding(ctx, text)
			}

			if err != nil {
				break
			}

			vectors = append(vectors, vector)
		}
	}

	if err != nil {
		// Provider error bodies can contain input or credentials. Return only a safe sentinel.
		return nil, ErrTaxonomyServiceNotConfigured
	}

	if !validTaxonomyVectors(vectors, len(req.Texts)) {
		return nil, ErrTaxonomyServiceNotConfigured
	}

	return &models.TaxonomyEmbeddingResponse{Model: s.model, Vectors: vectors}, nil
}

func validTaxonomyVectors(vectors [][]float32, count int) bool {
	if len(vectors) != count {
		return false
	}

	dimension := 0
	for _, vector := range vectors {
		if len(vector) < 1 || len(vector) > 8192 || (dimension != 0 && len(vector) != dimension) {
			return false
		}

		dimension = len(vector)

		var sum float64

		for _, value := range vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return false
			}

			sum += float64(value) * float64(value)
		}

		if sum == 0 {
			return false
		}
	}

	return true
}
