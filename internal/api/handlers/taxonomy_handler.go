package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/api/validation"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

// TaxonomyService is the application service used by taxonomy HTTP handlers.
type TaxonomyService interface { //nolint:interfacebloat // handlers share one cohesive taxonomy application boundary.
	GetAppliedContext(ctx context.Context, tenantID string) (*models.TaxonomyAppliedContext, error)
	ApplyContext(ctx context.Context, input models.ApplyTaxonomyContextRequest) (*models.TaxonomyAppliedContext, error)
	RemoveTopic(ctx context.Context, topicID uuid.UUID, req models.RemoveTaxonomyTopicRequest) (*models.TaxonomyTopicMutationResponse, error)
	GetFeedbackRecordTopicAssignments(
		ctx context.Context, recordID uuid.UUID, tenantID string,
	) (*models.FeedbackRecordTopicAssignmentsResponse, error)
	MergeTopic(ctx context.Context, topicID uuid.UUID, req models.MergeTaxonomyTopicRequest) (*models.TaxonomyTopicMutationResponse, error)
	MoveTopic(ctx context.Context, topicID uuid.UUID, req models.MoveTaxonomyTopicRequest) (*models.TaxonomyTopicMutationResponse, error)
	AddTopic(ctx context.Context, req models.AddTaxonomyTopicRequest) (*models.TaxonomyTopicMutationResponse, error)
	RenameTopic(ctx context.Context, nodeID uuid.UUID, req models.RenameTaxonomyTopicRequest) (*models.TaxonomyTopicMutationResponse, error)
	GetTopics(ctx context.Context, tenantID string) (*models.TaxonomyTopicsResponse, error)
	ListFieldOptions(ctx context.Context, tenantID string) (*models.TaxonomyFieldsResponse, error)
	StartManualRun(ctx context.Context, req models.CreateTaxonomyRunRequest) (*models.CreateTaxonomyRunResponse, error)
	ListRuns(ctx context.Context, filters models.ListTaxonomyRunsFilters) (*models.ListTaxonomyRunsResponse, error)
	GetRun(ctx context.Context, runID uuid.UUID, tenantID string) (*models.TaxonomyRun, error)
	GetActiveTree(ctx context.Context, scope models.TaxonomyScope) (*models.TaxonomyTreeResponse, error)
	GetTree(ctx context.Context, runID uuid.UUID, tenantID string) (*models.TaxonomyTreeResponse, error)
	RenameNode(ctx context.Context, nodeID uuid.UUID, req models.RenameTaxonomyNodeRequest) (*models.TaxonomyNode, error)
	RemoveNode(ctx context.Context, nodeID uuid.UUID, filters models.RemoveTaxonomyNodeFilters) (*models.TaxonomyNode, error)
	ListNodeRecords(
		ctx context.Context,
		nodeID uuid.UUID,
		filters models.TaxonomyNodeRecordsFilters,
	) (*models.TaxonomyNodeRecordsResponse, error)
	GetNodeRecordCounts(
		ctx context.Context,
		runID uuid.UUID,
		tenantID string,
	) (*models.TaxonomyRecordCountsResponse, error)
}

// FeedbackRecordTaxonomyService resolves the active directory assignment for one record.
type FeedbackRecordTaxonomyService interface {
	GetFeedbackRecordTaxonomy(
		ctx context.Context, recordID uuid.UUID, tenantID string,
	) (*models.FeedbackRecordTaxonomyResponse, error)
}

// TaxonomyHandler hosts public taxonomy API endpoints.
type TaxonomyHandler struct {
	service        TaxonomyService
	recordTaxonomy FeedbackRecordTaxonomyService
	jobs           TaxonomyJobService
	drafts         TaxonomyDraftService
}

// TaxonomyHandlerDependencies names the services each public taxonomy surface consumes.
type TaxonomyHandlerDependencies struct {
	Service        TaxonomyService
	RecordTaxonomy FeedbackRecordTaxonomyService
	Jobs           TaxonomyJobService
	Drafts         TaxonomyDraftService
}

// NewTaxonomyHandler creates a public taxonomy handler with explicit dependencies.
func NewTaxonomyHandler(dependencies TaxonomyHandlerDependencies) *TaxonomyHandler {
	return &TaxonomyHandler{
		service:        dependencies.Service,
		recordTaxonomy: dependencies.RecordTaxonomy,
		jobs:           dependencies.Jobs,
		drafts:         dependencies.Drafts,
	}
}

// ListFields returns taxonomy-capable feedback fields.
func (h *TaxonomyHandler) ListFields(w http.ResponseWriter, r *http.Request) {
	if err := validation.RejectUnknownQueryParams(r, "tenant_id"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	tenantID := r.URL.Query().Get("tenant_id")

	result, err := h.service.ListFieldOptions(r.Context(), tenantID)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// CreateRun starts a manual taxonomy generation run.
func (h *TaxonomyHandler) CreateRun(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	var req models.CreateTaxonomyRunRequest
	if !decodeAndValidateJSONBody(w, r, &req, maxSmallJSONBodyBytes) {
		return
	}

	result, err := h.service.StartManualRun(r.Context(), req)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	status := http.StatusAccepted
	if result.InProgress {
		status = http.StatusOK
	}

	response.RespondJSON(w, status, result)
}

// ListRuns returns taxonomy run history.
func (h *TaxonomyHandler) ListRuns(w http.ResponseWriter, r *http.Request) {
	filters := models.ListTaxonomyRunsFilters{}
	if err := validation.ValidateAndDecodeQueryParams(r, &filters); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	result, err := h.service.ListRuns(r.Context(), filters)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// GetRun returns a taxonomy run by ID.
func (h *TaxonomyHandler) GetRun(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseUUIDPathValue(w, r, "run_id")
	if !ok {
		return
	}

	if err := validation.RejectUnknownQueryParams(r, "tenant_id"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	result, err := h.service.GetRun(r.Context(), runID, r.URL.Query().Get("tenant_id"))
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// GetActiveTree returns the active taxonomy tree for a field scope.
func (h *TaxonomyHandler) GetActiveTree(w http.ResponseWriter, r *http.Request) {
	scope, ok := taxonomyScopeFromQuery(w, r)
	if !ok {
		return
	}

	result, err := h.service.GetActiveTree(r.Context(), scope)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// GetTree returns a taxonomy tree for a run.
func (h *TaxonomyHandler) GetTree(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseUUIDPathValue(w, r, "run_id")
	if !ok {
		return
	}

	if err := validation.RejectUnknownQueryParams(r, "tenant_id"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	result, err := h.service.GetTree(r.Context(), runID, r.URL.Query().Get("tenant_id"))
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// GetFeedbackRecordTaxonomy returns a record's active directory taxonomy path.
func (h *TaxonomyHandler) GetFeedbackRecordTaxonomy(w http.ResponseWriter, r *http.Request) {
	recordID, ok := parseUUIDPathValue(w, r, "id")
	if !ok {
		return
	}

	filters := models.FeedbackRecordTaxonomyFilters{}
	if err := validation.ValidateAndDecodeQueryParams(r, &filters); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.recordTaxonomy == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	result, err := h.recordTaxonomy.GetFeedbackRecordTaxonomy(r.Context(), recordID, filters.TenantID)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// RecordCounts returns the feedback-record count for every visible node in a taxonomy run.
func (h *TaxonomyHandler) RecordCounts(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseUUIDPathValue(w, r, "run_id")
	if !ok {
		return
	}

	if err := validation.RejectUnknownQueryParams(r, "tenant_id"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	result, err := h.service.GetNodeRecordCounts(r.Context(), runID, r.URL.Query().Get("tenant_id"))
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// RenameNode renames a taxonomy node.
func (h *TaxonomyHandler) RenameNode(w http.ResponseWriter, r *http.Request) {
	nodeID, ok := parseUUIDPathValue(w, r, "node_id")
	if !ok {
		return
	}

	var req models.RenameTaxonomyNodeRequest
	if !decodeAndValidateJSONBody(w, r, &req, maxSmallJSONBodyBytes) {
		return
	}

	result, err := h.service.RenameNode(r.Context(), nodeID, req)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// RemoveNode soft-removes a taxonomy node.
func (h *TaxonomyHandler) RemoveNode(w http.ResponseWriter, r *http.Request) {
	nodeID, ok := parseUUIDPathValue(w, r, "node_id")
	if !ok {
		return
	}

	filters := models.RemoveTaxonomyNodeFilters{}
	if err := validation.ValidateAndDecodeQueryParams(r, &filters); err != nil {
		response.RespondError(w, r, err)

		return
	}

	result, err := h.service.RemoveNode(r.Context(), nodeID, filters)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

// ListNodeRecords returns feedback records assigned to a taxonomy node.
func (h *TaxonomyHandler) ListNodeRecords(w http.ResponseWriter, r *http.Request) {
	nodeID, ok := parseUUIDPathValue(w, r, "node_id")
	if !ok {
		return
	}

	filters := models.TaxonomyNodeRecordsFilters{}
	if err := validation.ValidateAndDecodeQueryParams(r, &filters); err != nil {
		response.RespondError(w, r, err)

		return
	}

	result, err := h.service.ListNodeRecords(r.Context(), nodeID, filters)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}

func parseUUIDPathValue(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	raw := r.PathValue(name)
	if raw == "" {
		response.RespondInvalidParams(w, r, response.InvalidParam{Name: name, Reason: "is required"})

		return uuid.Nil, false
	}

	id, err := uuid.Parse(raw)
	if err != nil {
		response.RespondInvalidParams(w, r, response.InvalidParam{Name: name, Reason: "must be a valid UUID"})

		return uuid.Nil, false
	}

	return id, true
}

func taxonomyScopeFromQuery(w http.ResponseWriter, r *http.Request) (models.TaxonomyScope, bool) {
	if err := validation.RejectUnknownQueryParams(r, "scope_type", "tenant_id", "source_type", "source_id", "field_id"); err != nil {
		response.RespondError(w, r, err)

		return models.TaxonomyScope{}, false
	}

	scope := models.TaxonomyScope{
		ScopeType:  models.TaxonomyScopeType(r.URL.Query().Get("scope_type")),
		TenantID:   r.URL.Query().Get("tenant_id"),
		SourceType: r.URL.Query().Get("source_type"),
		SourceID:   r.URL.Query().Get("source_id"),
		FieldID:    r.URL.Query().Get("field_id"),
	}
	if err := validation.ValidateStruct(scope); err != nil {
		response.RespondError(w, r, err)

		return models.TaxonomyScope{}, false
	}

	return scope, true
}

func respondTaxonomyError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, service.ErrTaxonomyEmbeddingsNotConfigured) {
		response.RespondServiceUnavailable(w, r, "Taxonomy requires Hub embeddings to be configured.")

		return
	}

	if errors.Is(err, service.ErrTaxonomyOrganizationAIPaused) ||
		errors.Is(err,
			service.ErrTaxonomyServiceNotConfigured) ||
		errors.Is(err,
			service.ErrTaxonomyServiceStartFailed) {
		response.RespondServiceUnavailable(w, r, "Taxonomy service is not available.")

		return
	}

	response.RespondError(w, r, err)
}
