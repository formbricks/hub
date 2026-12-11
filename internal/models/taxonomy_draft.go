package models

import (
	"time"

	"github.com/google/uuid"
)

// TaxonomyDraftMaxRequestReceipts bounds distinct mutation IDs per draft operation, not topic assignments.
const TaxonomyDraftMaxRequestReceipts = 10000

// CreateTaxonomyDraftRequest captures the live tree the application administrator reviewed.
type CreateTaxonomyDraftRequest struct {
	TenantID         string    `json:"tenant_id"         validate:"required,no_null_bytes,no_replacement_char,min=1,max=255"`
	TreeID           uuid.UUID `json:"tree_id"           validate:"required"`
	ExpectedRevision int64     `json:"expected_revision" validate:"required,min=1"`
	ActorID          string    `json:"actor_id"          validate:"required,no_null_bytes,no_replacement_char,min=1,max=255"`
	MutationID       uuid.UUID `json:"mutation_id"       validate:"required"`
}

// CreateTaxonomyDraftInput keeps deployment/test admission thresholds out of public requests.
type CreateTaxonomyDraftInput struct {
	Request            CreateTaxonomyDraftRequest
	MinimumAnswerCount int
}

// TaxonomyDraft contains progress identities, never original answers or business documents.
type TaxonomyDraft struct {
	ID           uuid.UUID `json:"id"`
	TenantID     string    `json:"tenant_id"`
	RunID        uuid.UUID `json:"run_id"`
	BaseRunID    uuid.UUID `json:"base_run_id"`
	BaseTreeID   uuid.UUID `json:"base_tree_id"`
	BaseRevision int64     `json:"base_revision"`
	JobID        uuid.UUID `json:"job_id"`
	State        string    `json:"state"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// TaxonomyDraftTree exposes the private preview's current revision without changing legacy run JSON.
type TaxonomyDraftTree struct {
	Run      TaxonomyRun   `json:"run"`
	Root     *TaxonomyNode `json:"root"`
	Revision int64         `json:"revision"`
}

// TaxonomyDraftReview is served only through the application's organization-admin draft workflow.
type TaxonomyDraftReview struct {
	RequiresRebuild bool               `json:"requires_rebuild"`
	Draft           *TaxonomyDraft     `json:"draft"`
	Job             *TaxonomyJob       `json:"job"`
	Tree            *TaxonomyDraftTree `json:"tree"`
}

// TaxonomyDraftActionRequest records an administrator's retry-safe Apply or Discard decision.
type TaxonomyDraftActionRequest struct {
	TenantID   string    `json:"tenant_id"   validate:"required,no_null_bytes,no_replacement_char,min=1,max=255"`
	ActorID    string    `json:"actor_id"    validate:"required,no_null_bytes,no_replacement_char,min=1,max=255"`
	MutationID uuid.UUID `json:"mutation_id" validate:"required"`
}
