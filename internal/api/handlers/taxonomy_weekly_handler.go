package handlers

import (
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/api/validation"
	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

const taxonomyWeeklyDefaultPageSize = 20

// GetWeeklyAdditions lists public names from the latest completed automatic discovery.
func (h *TaxonomyHandler) GetWeeklyAdditions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r, "tenant_id", "job_id", "after", "limit"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.jobs == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy processing is not available.")

		return
	}

	input := models.TaxonomyWeeklyAdditionsQuery{TenantID: r.URL.Query().Get("tenant_id"), Limit: taxonomyWeeklyDefaultPageSize}
	for _, field := range []struct {
		name string
		id   *uuid.UUID
	}{{"job_id", &input.JobID}, {"after", &input.After}} {
		if r.URL.Query().Has(field.name) {
			id, err := uuid.Parse(r.URL.Query().Get(field.name))
			if err != nil || id == uuid.Nil {
				response.RespondError(w, r, huberrors.NewValidationError(field.name, "a nonzero UUID is required"))

				return
			}

			*field.id = id
		}
	}

	if r.URL.Query().Has("limit") {
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil {
			response.RespondError(w, r, huberrors.NewValidationError("limit", "a page size from 1 to 100 is required"))

			return
		}

		input.Limit = limit
	}

	result, err := h.jobs.GetWeeklyAdditions(r.Context(), input)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}
