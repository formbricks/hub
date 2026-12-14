package handlers

import (
	"context"
	"encoding/json/jsontext"
	"net/http"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/api/validation"
	"github.com/formbricks/hub/internal/models"
)

// TaxonomyJobService is the durable work boundary, separate from tree generation and record reads.
type TaxonomyJobService interface {
	CreateRefresh(ctx context.Context, request models.CreateTaxonomyRefreshRequest) (*models.TaxonomyJob, error)
	ResumeJob(ctx context.Context, jobID uuid.UUID, request models.ResumeTaxonomyJobRequest) (*models.TaxonomyJob, error)
	GetJob(ctx context.Context, tenantID string, jobID uuid.UUID) (*models.TaxonomyJob, error)
	GetWeeklyAdditions(ctx context.Context, query models.TaxonomyWeeklyAdditionsQuery) (*models.TaxonomyWeeklyAdditions, error)
}

// Refresh accepts bounded, retry-safe work while the published tree remains available.
func (h *TaxonomyHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.jobs == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy processing is not available.")

		return
	}

	var input models.CreateTaxonomyRefreshRequest
	if !decodeAndValidateJSONBody(w, r, &input, maxSmallJSONBodyBytes, jsontext.AllowInvalidUTF8(false)) {
		return
	}

	job, err := h.jobs.CreateRefresh(r.Context(), input)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusAccepted, job)
}

// GetJob reports only the requested tenant's source-free progress metadata.
func (h *TaxonomyHandler) GetJob(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r, "tenant_id"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.jobs == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy processing is not available.")

		return
	}

	id, ok := parseUUIDPathValue(w, r, "job_id")
	if !ok {
		return
	}

	job, err := h.jobs.GetJob(r.Context(), r.URL.Query().Get("tenant_id"), id)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, job)
}
