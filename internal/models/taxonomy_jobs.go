package models

import (
	"time"

	"github.com/google/uuid"
)

// TaxonomyProcessingLimits is trusted deployment policy for one explicit processing window.
type TaxonomyProcessingLimits struct {
	MaxComputeBatches       int64
	MaxActiveComputeSeconds int64
}

// Supported and default processing-window limits are independent of provider cost estimates.
const (
	TaxonomyMaximumComputeBatches       int64 = 100000
	TaxonomyMaximumActiveComputeSeconds int64 = 86400
	TaxonomyDefaultComputeBatches       int64 = 1000
	TaxonomyDefaultActiveComputeSeconds int64 = 1800
)

// ActiveComputeMilliseconds converts deployment seconds into the persisted accounting unit.
func (limits TaxonomyProcessingLimits) ActiveComputeMilliseconds() int64 {
	return limits.MaxActiveComputeSeconds * int64(time.Second/time.Millisecond)
}

// DefaultTaxonomyProcessingLimits bounds a job without estimating monetary spend.
func DefaultTaxonomyProcessingLimits() TaxonomyProcessingLimits {
	return TaxonomyProcessingLimits{
		MaxComputeBatches:       TaxonomyDefaultComputeBatches,
		MaxActiveComputeSeconds: TaxonomyDefaultActiveComputeSeconds,
	}
}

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

// ResumeTaxonomyJobRequest grants a new window without changing frozen input membership.
type ResumeTaxonomyJobRequest = TaxonomyCurationCommand

// TaxonomyJobContext identifies only the complete applied configuration frozen for this work.
type TaxonomyJobContext struct {
	GraphID               *string `json:"graph_id"`
	Revision              int64   `json:"revision"`
	ConfigurationRevision int64   `json:"configuration_revision"`
}

// TaxonomyJobBudget reports admissions and active compute, without inferring token cost.
type TaxonomyJobBudget struct {
	ComputeBatchLimit              int64 `json:"compute_batch_limit"`
	ActiveComputeMillisecondsLimit int64 `json:"active_compute_milliseconds_limit"`
	ComputeBatches                 int64 `json:"compute_batches"`
	ActiveComputeMilliseconds      int64 `json:"active_compute_milliseconds"`
	TotalComputeBatches            int64 `json:"total_compute_batches"`
	TotalActiveComputeMilliseconds int64 `json:"total_active_compute_milliseconds"`
	ResumeCount                    int64 `json:"resume_count"`
}

// TaxonomyJob is progress metadata; original text and business documents never leave through it.
type TaxonomyJob struct {
	Budget                  TaxonomyJobBudget  `json:"budget"`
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
	Resumable               bool               `json:"resumable"`
	Cutoff                  time.Time          `json:"cutoff"`
	CreatedAt               time.Time          `json:"created_at"`
	UpdatedAt               time.Time          `json:"updated_at"`
}

// TaxonomyClassificationBatch is private worker data, never an API response or queue payload.
type TaxonomyClassificationBatch struct {
	Attempt int
	Token   uuid.UUID
	Request TaxonomyClassifyRequest
	// MatchedTreeRevision is the curated revision a live-tree batch was offered, when that
	// vocabulary is exactly a published revision. Nil when the batch also carried the job's own
	// proposals, or for a private tree: publication then stamps its own revision, as before.
	MatchedTreeRevision *int64
}

// TaxonomyDiscoveryBatch freezes the current staged vocabulary as well as the receiving snapshot.
type TaxonomyDiscoveryBatch struct {
	Attempt       int
	Token         uuid.UUID
	CandidateHash string
	Request       TaxonomyDiscoverRequest
}

// TaxonomyRunnableJob is scheduling metadata with an explicit receiving tenant.
type TaxonomyRunnableJob struct {
	TenantID string
	ID       uuid.UUID
}
