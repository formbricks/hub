package models

import "github.com/google/uuid"

// TaxonomyTopicsResponse is the live curated tree, retaining the adopted root and topic IDs.
// Revision guards topic writes independently of background generation and assignment jobs.
type TaxonomyTopicsResponse struct {
	TreeID   uuid.UUID     `json:"tree_id"`
	RunID    uuid.UUID     `json:"run_id"`
	Revision int64         `json:"revision"`
	Root     *TaxonomyNode `json:"root"`
}

// RenameTaxonomyTopicRequest changes future matching vocabulary without replacing established links.
type RenameTaxonomyTopicRequest struct {
	TenantID         string `json:"tenant_id"         validate:"required,no_null_bytes,no_replacement_char,min=1,max=255"`
	ActorID          string `json:"actor_id"          validate:"required,no_null_bytes,min=1,max=255"`
	Label            string `json:"label"             validate:"required,no_null_bytes,min=1,max=2048"`
	ExpectedRevision int64  `json:"expected_revision" validate:"required,min=1"`
}

// TaxonomyTopicMutationResponse returns the resulting curation token, including for an identical retry.
type TaxonomyTopicMutationResponse struct {
	Node     *TaxonomyNode `json:"node"`
	Revision int64         `json:"revision"`
}
