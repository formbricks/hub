package models

import "github.com/google/uuid"

// Compute transport bounds, separate from the size of historical stored topic vocabularies.
const (
	TaxonomyClassifyBodyBytes             = 16 * 1024 * 1024
	TaxonomyClassifyRecordLimit           = 32
	TaxonomyClassifyTopicLimit            = 10_000
	TaxonomyClassifyAliasLimit            = 1_000
	TaxonomyClassifyLabelCharacters       = 2_048
	TaxonomyClassifyTextBytes             = 120_000
	TaxonomyClassifyQuestionChars         = 10_000
	TaxonomyClassifyContextBytes          = 262_144
	TaxonomyClassifyDepthLimit            = 4
	TaxonomyClassifyIdentityChars         = 255
	TaxonomyClassifyMetadataBytes         = 512
	TaxonomyClassifyUsageDimensions       = 64
	TaxonomyClassifyUsageKeyBytes         = 64
	TaxonomyClassifyUsageMaxCount   int64 = 9_007_199_254_740_991
)

// TaxonomyClassifyContext identifies the complete applied snapshot actually used by compute.
type TaxonomyClassifyContext struct {
	GraphID  *string `json:"graph_id"`
	Revision int64   `json:"revision"`
	Document string  `json:"document"`
}

// TaxonomyClassifyTopic carries stable curated identity and its complete active matching vocabulary.
type TaxonomyClassifyTopic struct {
	ID       uuid.UUID  `json:"id"`
	ParentID *uuid.UUID `json:"parent_id"`
	Label    string     `json:"label"`
	Aliases  []string   `json:"aliases"`
}

// TaxonomyClassifyRecord is an immutable eligible original answer, with translation only as an aid.
type TaxonomyClassifyRecord struct {
	ID          uuid.UUID `json:"id"`
	Text        string    `json:"text"`
	SourceHash  string    `json:"source_hash"`
	Question    string    `json:"question"`
	Translation *string   `json:"translation"`
}

// TaxonomyClassifyRequest is Hub's tenant/job/tree/source snapshot for bounded compute.
type TaxonomyClassifyRequest struct {
	TenantID     string                   `json:"tenant_id"`
	JobID        string                   `json:"job_id"`
	TreeID       uuid.UUID                `json:"tree_id"`
	TreeRevision int64                    `json:"tree_revision"`
	Context      TaxonomyClassifyContext  `json:"context"`
	Topics       []TaxonomyClassifyTopic  `json:"topics"`
	Records      []TaxonomyClassifyRecord `json:"records"`
}

// TaxonomyClassifyStatus distinguishes completed no-match work from unavailable or unfinished work.
type TaxonomyClassifyStatus string

// Classification states distinguish successful no-match work from unavailable compute.
const (
	TaxonomyClassifyCompleted   TaxonomyClassifyStatus = "completed"
	TaxonomyClassifyFailed      TaxonomyClassifyStatus = "failed"
	TaxonomyClassifyUnsupported TaxonomyClassifyStatus = "unsupported"
	TaxonomyClassifyIncomplete  TaxonomyClassifyStatus = "incomplete"
)

// TaxonomyClassifyAssignment contains only validated source positions, never copied evidence text.
type TaxonomyClassifyAssignment struct {
	TopicID  uuid.UUID                    `json:"topic_id"`
	Evidence []TaxonomyAssignmentEvidence `json:"evidence"`
}

// TaxonomyClassifyRecordResult cannot publish partial assignments as a completed answer.
type TaxonomyClassifyRecordResult struct {
	ID              uuid.UUID                    `json:"id"`
	SourceHash      string                       `json:"source_hash"`
	Status          TaxonomyClassifyStatus       `json:"status"`
	Reason          *string                      `json:"reason"`
	Assignments     []TaxonomyClassifyAssignment `json:"assignments"`
	Provider        string                       `json:"provider"`
	Model           string                       `json:"model"`
	Usage           map[string]int64             `json:"usage"`
	ChunksCompleted *int                         `json:"chunks_completed"`
	ChunksTotal     *int                         `json:"chunks_total"`
}

// TaxonomyClassifyAppliedContext is the actual context attribution returned by compute.
type TaxonomyClassifyAppliedContext struct {
	GraphID  *string `json:"graph_id"`
	Revision int64   `json:"revision"`
}

// TaxonomyClassifyResponse is validated against the complete request roster before persistence.
type TaxonomyClassifyResponse struct {
	TenantID     string                         `json:"tenant_id"`
	JobID        string                         `json:"job_id"`
	TreeID       uuid.UUID                      `json:"tree_id"`
	TreeRevision int64                          `json:"tree_revision"`
	Context      TaxonomyClassifyAppliedContext `json:"context"`
	Records      []TaxonomyClassifyRecordResult `json:"records"`
}
