package models

import "github.com/google/uuid"

// Processing bounds for the curated tree; generated hierarchy validation remains separate.
const (
	MaxCuratedTaxonomyLevels   = 4
	MaxCuratedTaxonomyTopics   = 10000
	MaxCuratedTaxonomySynonyms = 10000
	MaxTaxonomyTopicLabelRunes = 2048
	MaxTaxonomyExclusionTerms  = 100000
	MaxTaxonomyExclusionBytes  = 8 * 1024 * 1024
)

// TaxonomyCurationCommand carries the actor, concurrency token and retry identity of a structural edit.
type TaxonomyCurationCommand struct {
	TenantID         string    `json:"tenant_id"         validate:"required,no_null_bytes,no_replacement_char,min=1,max=255"`
	ActorID          string    `json:"actor_id"          validate:"required,no_null_bytes,min=1,max=255"`
	ExpectedRevision int64     `json:"expected_revision" validate:"required,min=1"`
	MutationID       uuid.UUID `json:"mutation_id"       validate:"required"`
}

// RemoveTaxonomyTopicRequest retires a complete visible subtree under curation and retry guards.
type RemoveTaxonomyTopicRequest = TaxonomyCurationCommand

// AddTaxonomyTopicRequest creates an empty topic under a visible parent, including the tree root.
type AddTaxonomyTopicRequest struct {
	TaxonomyCurationCommand

	ParentID uuid.UUID `json:"parent_id" validate:"required"`
	Label    string    `json:"label"     validate:"required,no_null_bytes,min=1,max=2048"`
}

// MoveTaxonomyTopicRequest retains topic identity while changing its parent and ancestor rollups.
type MoveTaxonomyTopicRequest struct {
	TaxonomyCurationCommand

	ParentID uuid.UUID `json:"parent_id" validate:"required"`
}

// MergeTaxonomyTopicRequest replaces a source identity with the visible destination.
type MergeTaxonomyTopicRequest struct {
	TaxonomyCurationCommand

	TargetID uuid.UUID `json:"target_id" validate:"required"`
}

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
