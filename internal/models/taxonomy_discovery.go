package models

import "github.com/google/uuid"

// Discovery limits apply to one bounded compute batch, not to historical classification coverage.
const (
	TaxonomyDiscoveryCandidateLimit = 64
	TaxonomyDiscoveryMinimumSupport = 3
	TaxonomyDiscoveryExclusionLimit = 10_000
)

// TaxonomyDiscoverRequest carries the complete applied vocabulary and rejected historical meanings.
type TaxonomyDiscoverRequest struct {
	TaxonomyClassifyRequest

	ExcludedConcepts []string `json:"excluded_concepts"`
}

// TaxonomyDiscoverySupport references immutable originals without copying their evidence text.
type TaxonomyDiscoverySupport struct {
	RecordID   uuid.UUID                    `json:"record_id"`
	SourceHash string                       `json:"source_hash"`
	Evidence   []TaxonomyAssignmentEvidence `json:"evidence"`
}

// TaxonomyDiscoveryCandidate is a proposed addition; compute cannot activate it.
type TaxonomyDiscoveryCandidate struct {
	ID       uuid.UUID                  `json:"id"`
	ParentID *uuid.UUID                 `json:"parent_id"`
	Label    string                     `json:"label"`
	Support  []TaxonomyDiscoverySupport `json:"support"`
}

// TaxonomyDiscoverResponse attributes bounded proposals to their exact source/tree/context snapshot.
type TaxonomyDiscoverResponse struct {
	TenantID           string                         `json:"tenant_id"`
	JobID              string                         `json:"job_id"`
	TreeID             uuid.UUID                      `json:"tree_id"`
	TreeRevision       int64                          `json:"tree_revision"`
	Context            TaxonomyClassifyAppliedContext `json:"context"`
	Status             TaxonomyClassifyStatus         `json:"status"`
	Reason             *string                        `json:"reason"`
	Candidates         []TaxonomyDiscoveryCandidate   `json:"candidates"`
	WithheldCandidates int                            `json:"withheld_candidates"`
	RecordsExamined    int                            `json:"records_examined"`
	Provider           string                         `json:"provider"`
	Model              string                         `json:"model"`
	Usage              map[string]int64               `json:"usage"`
}
