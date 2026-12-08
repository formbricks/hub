package models

import (
	"time"

	"github.com/google/uuid"
)

// TaxonomyWeeklyAdditionsQuery pages one completed weekly publication in the receiving dataset.
type TaxonomyWeeklyAdditionsQuery struct {
	TenantID string
	JobID    uuid.UUID
	After    uuid.UUID
	Limit    int
}

// TaxonomyAddedTopic exposes the current public name, never discovery support or answer text.
type TaxonomyAddedTopic struct {
	ID    uuid.UUID `json:"id"`
	Label string    `json:"label"`
}

// TaxonomyWeeklyAdditions is empty until a weekly job atomically publishes to the live tree.
type TaxonomyWeeklyAdditions struct {
	JobID       *uuid.UUID           `json:"job_id"`
	TreeID      *uuid.UUID           `json:"tree_id"`
	CompletedAt *time.Time           `json:"completed_at"`
	Topics      []TaxonomyAddedTopic `json:"topics"`
	NextAfter   *uuid.UUID           `json:"next_after"`
}
