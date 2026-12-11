package handlers

import (
	"net/http"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/api/validation"
	"github.com/formbricks/hub/internal/models"
)

// RemoveTopic retires a revision-guarded topic subtree and records a retry receipt.
func (h *TaxonomyHandler) RemoveTopic(w http.ResponseWriter, r *http.Request) {
	if err := validation.RejectUnknownQueryParams(r); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	id, ok := parseUUIDPathValue(w, r, "topic_id")
	if !ok {
		return
	}

	var req models.RemoveTaxonomyTopicRequest
	if !decodeAndValidateJSONBody(w, r, &req, maxSmallJSONBodyBytes) {
		return
	}

	result, err := h.service.RemoveTopic(r.Context(), id, req)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// MergeTopic combines assignments and returns the destination identity.
func (h *TaxonomyHandler) MergeTopic(w http.ResponseWriter, r *http.Request) {
	if err := validation.RejectUnknownQueryParams(r); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	id, ok := parseUUIDPathValue(w, r, "topic_id")
	if !ok {
		return
	}

	var req models.MergeTaxonomyTopicRequest
	if !decodeAndValidateJSONBody(w, r, &req, maxSmallJSONBodyBytes) {
		return
	}

	result, err := h.service.MergeTopic(r.Context(), id, req)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// MoveTopic changes a parent while retaining stable topic identity and existing assignments.
func (h *TaxonomyHandler) MoveTopic(w http.ResponseWriter, r *http.Request) {
	if err := validation.RejectUnknownQueryParams(r); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	id, ok := parseUUIDPathValue(w, r, "topic_id")
	if !ok {
		return
	}

	var req models.MoveTaxonomyTopicRequest
	if !decodeAndValidateJSONBody(w, r, &req, maxSmallJSONBodyBytes) {
		return
	}

	result, err := h.service.MoveTopic(r.Context(), id, req)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// AddTopic creates a stable empty topic with atomic curation and retry guards.
func (h *TaxonomyHandler) AddTopic(w http.ResponseWriter, r *http.Request) {
	if err := validation.RejectUnknownQueryParams(r); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	var req models.AddTaxonomyTopicRequest
	if !decodeAndValidateJSONBody(w, r, &req, maxSmallJSONBodyBytes) {
		return
	}

	result, err := h.service.AddTopic(r.Context(), req)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusCreated, result)
}

// GetTopics returns the dataset's shared live curated tree.
func (h *TaxonomyHandler) GetTopics(w http.ResponseWriter, r *http.Request) {
	if err := validation.RejectUnknownQueryParams(r, "tenant_id"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	result, err := h.service.GetTopics(r.Context(), r.URL.Query().Get("tenant_id"))
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// RenameTopic applies a revision-guarded curation edit.
func (h *TaxonomyHandler) RenameTopic(w http.ResponseWriter, r *http.Request) {
	if err := validation.RejectUnknownQueryParams(r); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	id, ok := parseUUIDPathValue(w, r, "topic_id")
	if !ok {
		return
	}

	var req models.RenameTaxonomyTopicRequest
	if !decodeAndValidateJSONBody(w, r, &req, maxSmallJSONBodyBytes) {
		return
	}

	result, err := h.service.RenameTopic(r.Context(), id, req)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// GetFeedbackRecordTopicAssignments returns all direct matches and their inferred current paths.
func (h *TaxonomyHandler) GetFeedbackRecordTopicAssignments(w http.ResponseWriter, r *http.Request) {
	recordID, ok := parseUUIDPathValue(w, r, "id")
	if !ok {
		return
	}

	filters := models.FeedbackRecordTaxonomyFilters{}
	if err := validation.ValidateAndDecodeQueryParams(r, &filters); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	result, err := h.service.GetFeedbackRecordTopicAssignments(r.Context(), recordID, filters.TenantID)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}
