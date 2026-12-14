package models

import "github.com/google/uuid"

// TaxonomyAssignmentEvidence refers to Unicode code points in the immutable original answer.
type TaxonomyAssignmentEvidence struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// TaxonomyTopicAssignment is a direct match with current inferred ancestor path and honest provenance.
type TaxonomyTopicAssignment struct {
	TopicID             uuid.UUID                        `json:"topic_id"`
	Path                []FeedbackRecordTaxonomyPathNode `json:"path"`
	Provenance          string                           `json:"provenance"`
	Evidence            []TaxonomyAssignmentEvidence     `json:"evidence"`
	SourceHash          string                           `json:"source_hash"`
	MatchedTreeRevision *int64                           `json:"matched_tree_revision"`
	GraphID             *string                          `json:"graph_id"`
	ContextRevision     *int64                           `json:"context_revision"`
	Provider            *string                          `json:"provider"`
	Model               *string                          `json:"model"`
}

// FeedbackRecordTopicAssignmentsResponse separates live matches from background processing state.
type FeedbackRecordTopicAssignmentsResponse struct {
	Status          string                    `json:"status"`
	RunID           *uuid.UUID                `json:"run_id"`
	TreeRevision    *int64                    `json:"tree_revision"`
	ProcessingState *string                   `json:"processing_state"`
	Reason          *string                   `json:"reason"`
	Assignments     []TaxonomyTopicAssignment `json:"assignments"`
}
