package handlers

import (
	"encoding/json/jsontext"
	"net/http"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/api/validation"
	"github.com/formbricks/hub/internal/models"
)

// ResumeJob grants one explicit window under the same actor, tenant and snapshot guards as Refresh.
func (h *TaxonomyHandler) ResumeJob(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r); err != nil {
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

	var input models.ResumeTaxonomyJobRequest
	if !decodeAndValidateJSONBody(w, r, &input, maxSmallJSONBodyBytes, jsontext.AllowInvalidUTF8(false)) {
		return
	}

	job, err := h.jobs.ResumeJob(r.Context(), id, input)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusAccepted, job)
}
