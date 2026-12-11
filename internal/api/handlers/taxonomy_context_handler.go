package handlers

import (
	"encoding/json/jsontext"
	"net/http"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/api/validation"
	"github.com/formbricks/hub/internal/models"
)

// GetAppliedContext returns the complete currently usable context, including explicit absence.
func (h *TaxonomyHandler) GetAppliedContext(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r, "tenant_id"); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	value, err := h.service.GetAppliedContext(r.Context(), r.URL.Query().Get("tenant_id"))
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, value)
}

// ApplyContext accepts a strictly validated complete delivery from Formbricks.
func (h *TaxonomyHandler) ApplyContext(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if err := validation.RejectUnknownQueryParams(r); err != nil {
		response.RespondError(w, r, err)

		return
	}

	if h.service == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy is not available.")

		return
	}

	var input models.ApplyTaxonomyContextRequest
	if !decodeAndValidateJSONBody(w, r, &input, models.TaxonomyContextMaxBodyBytes, jsontext.AllowInvalidUTF8(false)) {
		return
	}

	value, err := h.service.ApplyContext(r.Context(), input)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, value)
}
