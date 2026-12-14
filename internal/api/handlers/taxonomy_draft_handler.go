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

// TaxonomyDraftService is trusted application transport, not an end-user permission authority.
type TaxonomyDraftService interface {
	GetCurrentDraftReview(ctx context.Context, tenantID string) (*models.TaxonomyDraftReview, error)
	CreateDraft(ctx context.Context, request models.CreateTaxonomyDraftRequest) (*models.TaxonomyDraft, error)
	GetDraftReview(ctx context.Context, tenantID string, id uuid.UUID) (*models.TaxonomyDraftReview, error)
	ApplyDraft(ctx context.Context, id uuid.UUID, request models.TaxonomyDraftActionRequest) (*models.TaxonomyDraft, error)
	DiscardDraft(ctx context.Context, id uuid.UUID, request models.TaxonomyDraftActionRequest) (*models.TaxonomyDraft, error)
}

// CreateDraft is trusted application transport; Formbricks owns organization-role authorization.
func (h *TaxonomyHandler) CreateDraft(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.drafts == nil {
		response.RespondServiceUnavailable(w, r, "Draft processing is not configured.")

		return
	}

	var input models.CreateTaxonomyDraftRequest
	if !decodeAndValidateJSONBody(w, r, &input, maxSmallJSONBodyBytes, jsontext.AllowInvalidUTF8(false)) {
		return
	}

	draft, err := h.drafts.CreateDraft(r.Context(), input)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusAccepted, draft)
}

// GetDraftReview reads tenant-owned private draft progress for the application administrator.
func (h *TaxonomyHandler) GetDraftReview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r, "tenant_id"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.drafts == nil {
		response.RespondServiceUnavailable(w, r, "Draft processing is not configured.")

		return
	}

	id, ok := parseUUIDPathValue(w, r, "draft_id")
	if !ok {
		return
	}

	review, err := h.drafts.GetDraftReview(r.Context(), r.URL.Query().Get("tenant_id"), id)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, review)
}

// ApplyDraft queues finite catch-up; readers retain the live tree until the worker commits.
func (h *TaxonomyHandler) ApplyDraft(w http.ResponseWriter, r *http.Request) {
	h.mutateDraft(w, r, true)
}

// DiscardDraft fences private work without changing published routing.
func (h *TaxonomyHandler) DiscardDraft(w http.ResponseWriter, r *http.Request) {
	h.mutateDraft(w, r, false)
}

func (h *TaxonomyHandler) mutateDraft(w http.ResponseWriter, r *http.Request, apply bool) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.drafts == nil {
		response.RespondServiceUnavailable(w, r, "Draft processing is not configured.")

		return
	}

	id, ok := parseUUIDPathValue(w, r, "draft_id")
	if !ok {
		return
	}

	var input models.TaxonomyDraftActionRequest
	if !decodeAndValidateJSONBody(w, r, &input, maxSmallJSONBodyBytes, jsontext.AllowInvalidUTF8(false)) {
		return
	}

	status := http.StatusOK

	var (
		draft *models.TaxonomyDraft
		err   error
	)
	if apply {
		draft, err = h.drafts.ApplyDraft(r.Context(), id, input)
		status = http.StatusAccepted
	} else {
		draft, err = h.drafts.DiscardDraft(r.Context(), id, input)
	}

	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, status, draft)
}

// GetCurrentDraftReview recovers a tenant's current private review for an authorized application administrator.
func (h *TaxonomyHandler) GetCurrentDraftReview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r, "tenant_id"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.drafts == nil {
		response.RespondServiceUnavailable(w, r, "Draft processing is not configured.")

		return
	}

	review, err := h.drafts.GetCurrentDraftReview(r.Context(), r.URL.Query().Get("tenant_id"))
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, review)
}
