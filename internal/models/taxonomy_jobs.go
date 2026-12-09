package models

import (
	"time"

	"github.com/google/uuid"
)

// TaxonomyJobMaxAttempts bounds retries of one original answer without changing its meaning.
const TaxonomyJobMaxAttempts = 5

// TaxonomyJobMaxRequestReceipts bounds distinct coalesced requests; retries reuse their receipt.
const TaxonomyJobMaxRequestReceipts = 10000

// TaxonomyDispatchLimit bounds each metadata inventory sweep across datasets.
const TaxonomyDispatchLimit = 500

// CreateTaxonomyRefreshRequest binds a retry to the tree the caller reviewed.
type CreateTaxonomyRefreshRequest struct {
	TaxonomyCurationCommand

	TreeID uuid.UUID `json:"tree_id" validate:"required"`
}

// TaxonomyJobContext identifies only the complete applied configuration frozen for this work.
type TaxonomyJobContext struct {
	GraphID               *string `json:"graph_id"`
	Revision              int64   `json:"revision"`
	ConfigurationRevision int64   `json:"configuration_revision"`
}

// TaxonomyJob is progress metadata; original text and business documents never leave through it.
type TaxonomyJob struct {
	ID                      uuid.UUID          `json:"id"`
	TenantID                string             `json:"tenant_id"`
	RunID                   uuid.UUID          `json:"run_id"`
	Kind                    string             `json:"kind"`
	State                   string             `json:"state"`
	Phase                   string             `json:"phase"`
	DiscoveryRecordCount    int64              `json:"discovery_record_count"`
	DiscoveryCompletedCount int64              `json:"discovery_completed_count"`
	DiscoveryCandidateCount int64              `json:"discovery_candidate_count"`
	TreeID                  uuid.UUID          `json:"tree_id"`
	TreeRevision            int64              `json:"tree_revision"`
	Context                 TaxonomyJobContext `json:"context"`
	RecordCount             int64              `json:"record_count"`
	CompletedCount          int64              `json:"completed_count"`
	FailedCount             int64              `json:"failed_count"`
	ExcludedCount           int64              `json:"excluded_count"`
	Reason                  *string            `json:"reason"`
	Cutoff                  time.Time          `json:"cutoff"`
	CreatedAt               time.Time          `json:"created_at"`
	UpdatedAt               time.Time          `json:"updated_at"`
}

// TaxonomyClassificationBatch is private worker data, never an API response or queue payload.
type TaxonomyClassificationBatch struct {
	Token   uuid.UUID
	Request TaxonomyClassifyRequest
}

// TaxonomyDiscoveryBatch freezes the current staged vocabulary as well as the receiving snapshot.
type TaxonomyDiscoveryBatch struct {
	Token         uuid.UUID
	CandidateHash string
	Request       TaxonomyDiscoverRequest
}

// TaxonomyRunnableJob is scheduling metadata with an explicit receiving tenant.
type TaxonomyRunnableJob struct {
	TenantID string
	ID       uuid.UUID
}
