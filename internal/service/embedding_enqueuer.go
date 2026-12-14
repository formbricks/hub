package service

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/formbricks/hub/internal/models"
)

// EmbeddingEnqueuer inserts the embedding jobs a feedback-record write owes inside that write's
// transaction, so the jobs commit with the write or not at all (repository.RecordWriteHook).
//
// Embeddings are the one enrichment with no other way to notice a lost job for a vector that
// already exists: a lost re-embed leaves the old vector in place, describing text the record no
// longer has. That is why they leave the best-effort event channel, which the webhook and classify
// providers still use.
type EmbeddingEnqueuer struct {
	inserter RiverTxBatchInserter
	builders []*EmbeddingJobBuilder
}

// NewEmbeddingEnqueuer creates an enqueuer for the given models; typically the raw search model
// and, when taxonomy is configured, the translated taxonomy model.
func NewEmbeddingEnqueuer(inserter RiverTxBatchInserter, builders ...*EmbeddingJobBuilder) *EmbeddingEnqueuer {
	return &EmbeddingEnqueuer{inserter: inserter, builders: builders}
}

// OwesCreate reports whether creating a record with this label and text owes any embedding job,
// before the record exists: exactly when some model's built input is non-empty, the rule jobFor
// applies to the created record.
func (e *EmbeddingEnqueuer) OwesCreate(req *models.CreateFeedbackRecordRequest) bool {
	record := &models.FeedbackRecord{
		FieldLabel: req.FieldLabel, ValueText: req.ValueText, FieldType: req.FieldType,
		SourceType: req.SourceType, Metadata: req.Metadata,
	}
	for _, builder := range e.builders {
		if builder.owesCreate(record) {
			return true
		}
	}

	return false
}

// EnqueueTx inserts, in dbTx, every embedding job event owes. An error must abort the write.
func (e *EmbeddingEnqueuer) EnqueueTx(ctx context.Context, dbTx pgx.Tx, event Event) error {
	tenantID := ""
	if record, ok := event.Data.(*models.FeedbackRecord); ok {
		tenantID = record.TenantID
	}

	return e.insert(ctx, dbTx, event.ID, recordIDFromEventData(event.Data), tenantID,
		func(builder *EmbeddingJobBuilder) (river.InsertManyParams, bool) { return builder.jobFor(event) })
}

// EnqueueTranslationTx inserts, in dbTx, the taxonomy re-embed a translation write owes: the
// taxonomy input prefers translated text, so a new (or cleared) translation changes it.
func (e *EmbeddingEnqueuer) EnqueueTranslationTx(ctx context.Context, dbTx pgx.Tx, feedbackRecordID uuid.UUID) error {
	var tenantID string
	if err := dbTx.QueryRow(ctx, `SELECT tenant_id FROM feedback_records WHERE id = $1`, feedbackRecordID).Scan(&tenantID); err != nil {
		return fmt.Errorf("resolve translation embedding tenant: %w", err)
	}

	return e.insert(ctx, dbTx, uuid.Nil, feedbackRecordID, tenantID,
		func(builder *EmbeddingJobBuilder) (river.InsertManyParams, bool) {
			return builder.translationJob(feedbackRecordID, tenantID)
		})
}

// insert writes the jobs owed (one per builder that owes one) in one statement. Counters are
// recorded at insert time: a transaction that later fails to commit overcounts by its jobs, which
// is rarer and cheaper than threading commit outcomes back here.
func (e *EmbeddingEnqueuer) insert(
	ctx context.Context, dbTx pgx.Tx, eventID, feedbackRecordID uuid.UUID, tenantID string,
	owed func(*EmbeddingJobBuilder) (river.InsertManyParams, bool),
) error {
	params := make([]river.InsertManyParams, 0, len(e.builders))
	owners := make([]*EmbeddingJobBuilder, 0, len(e.builders))

	for _, builder := range e.builders {
		if job, ok := owed(builder); ok {
			params = append(params, job)
			owners = append(owners, builder)
		}
	}

	if len(params) == 0 {
		return nil
	}

	if _, err := e.inserter.InsertManyTx(ctx, dbTx, params); err != nil {
		for _, owner := range owners {
			owner.recordEnqueueFailed(ctx)
		}

		slog.ErrorContext(ctx, "embedding: enqueue failed, write rolled back",
			"event_id", eventID,
			"feedback_record_id", feedbackRecordID,
			"tenant_id", tenantID,
			"error", err,
		)

		return fmt.Errorf("enqueue embedding jobs: %w", err)
	}

	for _, owner := range owners {
		owner.recordEnqueued(ctx)
	}

	slog.InfoContext(ctx, "embedding: jobs enqueued",
		"event_id", eventID,
		"feedback_record_id", feedbackRecordID,
		"tenant_id", tenantID,
		"jobs", len(params),
	)

	return nil
}
