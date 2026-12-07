package handlers

import (
	"context"
	"encoding/json/jsontext"
	"net/http"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/models"
)

// TaxonomyEmbeddingService exposes bounded, job-scoped retrieval compute.
type TaxonomyEmbeddingService interface {
	EmbedClassificationTexts(ctx context.Context, request models.TaxonomyEmbeddingRequest) (*models.TaxonomyEmbeddingResponse, error)
}

const maxTaxonomyEmbeddingBodyBytes = 3 << 20

// ClassificationEmbeddings reuses Hub provider configuration behind the internal token.
func (h *TaxonomyInternalHandler) ClassificationEmbeddings(w http.ResponseWriter, r *http.Request) {
	if h.embeddings == nil {
		response.RespondServiceUnavailable(w, r, "Taxonomy retrieval is not available.")

		return
	}

	var req models.TaxonomyEmbeddingRequest
	if !decodeAndValidateJSONBody(w, r, &req, maxTaxonomyEmbeddingBodyBytes, jsontext.AllowInvalidUTF8(false)) {
		return
	}

	result, err := h.embeddings.EmbedClassificationTexts(r.Context(), req)
	if err != nil {
		respondTaxonomyError(w, r, err)

		return
	}

	response.RespondJSON(w, http.StatusOK, result)
}
