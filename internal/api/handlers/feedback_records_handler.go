// Package handlers provides HTTP handlers for feedback records and health.
package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/api/validation"
	"github.com/formbricks/hub/internal/models"
)

// FeedbackRecordsService defines the interface for feedback records business logic.
type FeedbackRecordsService interface {
	CreateFeedbackRecord(ctx context.Context, req *models.CreateFeedbackRecordRequest) (*models.FeedbackRecord, error)
	CreateFeedbackRecordsBatch(
		ctx context.Context, tenantID string, items []models.BatchCreateFeedbackRecordItem,
	) (*models.BatchCreateFeedbackRecordsResponse, error)
	GetFeedbackRecord(ctx context.Context, id uuid.UUID) (*models.FeedbackRecord, error)
	ListFeedbackRecords(ctx context.Context, filters *models.ListFeedbackRecordsFilters) (*models.ListFeedbackRecordsResponse, error)
	UpdateFeedbackRecord(ctx context.Context, id uuid.UUID, req *models.UpdateFeedbackRecordRequest) (*models.FeedbackRecord, error)
	DeleteFeedbackRecord(ctx context.Context, id uuid.UUID) error
	CountFeedbackRecords(ctx context.Context, filters *models.ListFeedbackRecordsFilters) (int, error)
	DeleteFeedbackRecordsByIDs(ctx context.Context, tenantID string, ids []uuid.UUID) ([]uuid.UUID, error)
	DeleteFeedbackRecordsByUser(ctx context.Context, filters *models.DeleteFeedbackRecordsByUserFilters) (int, error)
}

// FeedbackRecordsHandler handles HTTP requests for feedback records.
type FeedbackRecordsHandler struct {
	service  FeedbackRecordsService
	taxonomy FeedbackRecordTaxonomyService
}

// NewFeedbackRecordsHandler creates a new feedback records handler.
func NewFeedbackRecordsHandler(service FeedbackRecordsService, taxonomy ...FeedbackRecordTaxonomyService) *FeedbackRecordsHandler {
	handler := &FeedbackRecordsHandler{service: service}
	if len(taxonomy) > 0 {
		handler.taxonomy = taxonomy[0]
	}

	return handler
}

// maxFeedbackRecordBodyBytes caps the create and update request bodies. Nothing else bounds
// the payload end to end, and every accepted byte of value_text is re-sent to the LLM and
// embedding providers by up to four enrichment pipelines (× retry attempts, re-triggered per
// edit) — so an unbounded body is an unbounded provider bill. 512 KiB comfortably fits any
// legitimate record (value_text is separately capped at 30k characters; the rest is metadata)
// while blocking multi-megabyte abuse before it is read into memory.
const maxFeedbackRecordBodyBytes = 512 << 10

// Create handles POST /v1/feedback-records.
func (h *FeedbackRecordsHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req models.CreateFeedbackRecordRequest

	if !decodeAndValidateJSONBody(w, r, &req, maxFeedbackRecordBodyBytes) {
		return
	}

	record, err := h.service.CreateFeedbackRecord(r.Context(), &req)
	if err != nil {
		response.SetTenantWriteConflictRetryAfter(w, err)
		response.RespondError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusCreated, record)
}

// maxBatchCreateBodyBytes caps the batch-create request body. A batch holds up to 100 records and
// a record's value_text alone may be 30,000 characters (up to ~120 KB of UTF-8), so the single-record
// cap cannot fit a full batch; 4 MiB fits 100 typical records with room to spare while still
// refusing a body large enough to strain the 15 s write deadline. Each record's metadata is still
// held to the single-record ceiling (models.MaxBatchCreateMetadataBytes), so no record is larger
// than a single create could store; embedding input (label and value_text) is capped per field.
const maxBatchCreateBodyBytes = 4 << 20

// BatchCreate handles POST /v1/feedback-records/batch-create.
func (h *FeedbackRecordsHandler) BatchCreate(w http.ResponseWriter, r *http.Request) {
	var req models.BatchCreateFeedbackRecordsRequest

	if !decodeAndValidateJSONBody(w, r, &req, maxBatchCreateBodyBytes) {
		return
	}

	resp, err := h.service.CreateFeedbackRecordsBatch(r.Context(), req.TenantID, req.Records)
	if err != nil {
		response.SetTenantWriteConflictRetryAfter(w, err)
		response.RespondErrorWithLogAttrs(w, r, err,
			"tenant_id_present", req.TenantID != "",
			"tenant_id_length", len(req.TenantID),
			"requested_records", len(req.Records),
		)

		return
	}

	response.RespondJSON(w, http.StatusOK, resp)
}

// Get handles GET /v1/feedback-records/{id}.
func (h *FeedbackRecordsHandler) Get(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		response.RespondInvalidParams(w, r, response.InvalidParam{Name: "id", Reason: "is required"})

		return
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		response.RespondInvalidParams(w, r, response.InvalidParam{Name: "id", Reason: "must be a valid UUID"})

		return
	}

	record, err := h.service.GetFeedbackRecord(r.Context(), id)
	if err != nil {
		response.RespondError(w, r, err)

		return
	}

	// Only the single-record response includes the read-time taxonomy view. Keep the
	// record available when the taxonomy lookup itself is temporarily unavailable.
	var assignment *models.FeedbackRecordTaxonomyResponse
	if h.taxonomy != nil {
		assignment, err = h.taxonomy.GetFeedbackRecordTaxonomy(r.Context(), id, record.TenantID)
		if err != nil {
			slog.ErrorContext(r.Context(), "feedback record taxonomy lookup failed", "record_id", id, "error", err)
		}
	}

	response.RespondJSON(w, http.StatusOK, struct {
		*models.FeedbackRecord

		Taxonomy *models.FeedbackRecordTaxonomyResponse `json:"taxonomy"`
	}{FeedbackRecord: record, Taxonomy: assignment})
}

// List handles GET /v1/feedback-records.
func (h *FeedbackRecordsHandler) List(w http.ResponseWriter, r *http.Request) {
	filters := &models.ListFeedbackRecordsFilters{}

	if err := validation.ValidateAndDecodeQueryParams(r, filters); err != nil {
		response.RespondError(w, r, err)

		return
	}

	result, err := h.service.ListFeedbackRecords(r.Context(), filters)
	if err != nil {
		response.RespondError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// Update handles PATCH /v1/feedback-records/{id}.
func (h *FeedbackRecordsHandler) Update(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		response.RespondInvalidParams(w, r, response.InvalidParam{Name: "id", Reason: "is required"})

		return
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		response.RespondInvalidParams(w, r, response.InvalidParam{Name: "id", Reason: "must be a valid UUID"})

		return
	}

	var req models.UpdateFeedbackRecordRequest

	if !decodeAndValidateJSONBody(w, r, &req, maxFeedbackRecordBodyBytes) {
		return
	}

	record, err := h.service.UpdateFeedbackRecord(r.Context(), id, &req)
	if err != nil {
		response.RespondError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, record)
}

// Delete handles DELETE /v1/feedback-records/{id}.
func (h *FeedbackRecordsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		response.RespondInvalidParams(w, r, response.InvalidParam{Name: "id", Reason: "is required"})

		return
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		response.RespondInvalidParams(w, r, response.InvalidParam{Name: "id", Reason: "must be a valid UUID"})

		return
	}

	if err := h.service.DeleteFeedbackRecord(r.Context(), id); err != nil {
		response.RespondError(w, r, err)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// DeleteByUser handles DELETE /v1/feedback-records?user_id=<id>[&tenant_id=<id>].
func (h *FeedbackRecordsHandler) DeleteByUser(w http.ResponseWriter, r *http.Request) {
	filters := &models.DeleteFeedbackRecordsByUserFilters{}

	if err := validation.ValidateAndDecodeQueryParams(r, filters); err != nil {
		response.RespondError(w, r, err)

		return
	}

	deletedCount, err := h.service.DeleteFeedbackRecordsByUser(r.Context(), filters)
	if err != nil {
		tenantIDLength := 0
		if filters.TenantID != nil {
			tenantIDLength = len(*filters.TenantID)
		}

		response.RespondErrorWithLogAttrs(w, r, err,
			"user_id_present", filters.UserID != "",
			"user_id_length", len(filters.UserID),
			"tenant_id_present", tenantIDLength > 0,
			"tenant_id_length", tenantIDLength,
		)

		return
	}

	resp := models.DeleteFeedbackRecordsByUserResponse{
		DeletedCount: int64(deletedCount),
		Message:      fmt.Sprintf("Successfully deleted %d feedback records", deletedCount),
	}

	response.RespondJSON(w, http.StatusOK, resp)
}

// DeleteBatch handles POST /v1/feedback-records/batch-delete.
func (h *FeedbackRecordsHandler) DeleteBatch(w http.ResponseWriter, r *http.Request) {
	var req models.BatchDeleteFeedbackRecordsRequest

	if !decodeAndValidateJSONBody(w, r, &req, maxSmallJSONBodyBytes) {
		return
	}

	deletedIDs, err := h.service.DeleteFeedbackRecordsByIDs(r.Context(), req.TenantID, req.IDs)
	if err != nil {
		response.RespondErrorWithLogAttrs(w, r, err,
			"tenant_id_present", req.TenantID != "",
			"tenant_id_length", len(req.TenantID),
			"requested_ids", len(req.IDs),
		)

		return
	}

	deletedSet := make(map[uuid.UUID]struct{}, len(deletedIDs))
	for _, id := range deletedIDs {
		deletedSet[id] = struct{}{}
	}

	// Echo both lists in request order so callers can reconcile rows deterministically.
	deleted := make([]uuid.UUID, 0, len(deletedSet))

	notDeleted := make([]uuid.UUID, 0, len(req.IDs))

	for _, id := range req.IDs {
		if _, ok := deletedSet[id]; ok {
			deleted = append(deleted, id)
		} else {
			notDeleted = append(notDeleted, id)
		}
	}

	response.RespondJSON(w, http.StatusOK, models.BatchDeleteFeedbackRecordsResponse{
		DeletedCount:  int64(len(deleted)),
		DeletedIDs:    deleted,
		NotDeletedIDs: notDeleted,
		Message:       fmt.Sprintf("Successfully deleted %d feedback records", len(deleted)),
	})
}

// Count handles GET /v1/feedback-records/count.
func (h *FeedbackRecordsHandler) Count(w http.ResponseWriter, r *http.Request) {
	filters := &models.ListFeedbackRecordsFilters{}

	// Count shares the list filters but not their ordering and paging, which cannot change a total.
	if err := validation.ValidateAndDecodeQueryParams(r, filters,
		validation.WithoutQueryParams("sort", "order", "limit", "cursor")); err != nil {
		response.RespondError(w, r, err)

		return
	}

	count, err := h.service.CountFeedbackRecords(r.Context(), filters)
	if err != nil {
		response.RespondError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, models.CountFeedbackRecordsResponse{Count: int64(count)})
}
