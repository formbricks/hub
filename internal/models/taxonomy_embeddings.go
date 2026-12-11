package models

import "github.com/google/uuid"

// TaxonomyEmbeddingRequest binds bounded redacted retrieval data to a running job.
type TaxonomyEmbeddingRequest struct {
	TenantID     string    `json:"tenant_id"`
	JobID        uuid.UUID `json:"job_id"`
	TreeID       uuid.UUID `json:"tree_id"`
	TreeRevision int64     `json:"tree_revision"`
	Query        bool      `json:"query"`
	Texts        []string  `json:"texts"`
}

// TaxonomyEmbeddingResponse identifies the provider model for every vector batch.
type TaxonomyEmbeddingResponse struct {
	Model   string      `json:"model"`
	Vectors [][]float32 `json:"vectors"`
}
