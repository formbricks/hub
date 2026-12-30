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

// EnqueueManyTx inserts, in dbTx, every embedding job the given events owe, in one statement: the
// batch-create counterpart of EnqueueTx, so a batch pays one round trip however many records it
// created. Every event's data must be a *models.FeedbackRecord of tenantID. An error must abort the
// write.
func (e *EmbeddingEnqueuer) EnqueueManyTx(ctx context.Context, dbTx pgx.Tx, tenantID string, events []Event) error {
	owed := make([]owedEmbeddingJob, 0, len(events)*len(e.builders))
	// owing holds the events that owe at least one job, for the per-record debug lines below.
	owing := make([]Event, 0, len(events))

	for _, event := range events {
		owes := false

		for _, builder := range e.builders {
			if job, ok := builder.jobFor(event); ok {
				owed = append(owed, owedEmbeddingJob{params: job, owner: builder})
				owes = true
			}
		}

		if owes {
			owing = append(owing, event)
		}
	}

	if err := e.insertOwed(ctx, dbTx, owed, "tenant_id", tenantID, "records", len(events)); err != nil {
		return err
	}

	// Per-record correlation for the batch line above, as single writes log it on theirs. Only
	// records that owed a job are named: a bare number or boolean owes none.
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		for _, event := range owing {
			slog.DebugContext(ctx, "embedding: batch record enqueued",
				"event_id", event.ID, "feedback_record_id", recordIDFromEventData(event.Data), "tenant_id", tenantID)
		}
	}

	return nil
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

// owedEmbeddingJob is one job to insert and the builder whose counters it moves.
type owedEmbeddingJob struct {
	params river.InsertManyParams
	owner  *EmbeddingJobBuilder
}

// insert writes the jobs one record owes (one per builder that owes one) in one statement.
func (e *EmbeddingEnqueuer) insert(
	ctx context.Context, dbTx pgx.Tx, eventID, feedbackRecordID uuid.UUID, tenantID string,
	owedBy func(*EmbeddingJobBuilder) (river.InsertManyParams, bool),
) error {
	owed := make([]owedEmbeddingJob, 0, len(e.builders))

	for _, builder := range e.builders {
		if job, ok := owedBy(builder); ok {
			owed = append(owed, owedEmbeddingJob{params: job, owner: builder})
		}
	}

	return e.insertOwed(ctx, dbTx, owed,
		"event_id", eventID, "feedback_record_id", feedbackRecordID, "tenant_id", tenantID)
}

// insertOwed writes the owed jobs in one statement; logAttrs identify the write in the log lines.
// Counters are recorded at insert time: a transaction that later fails to commit overcounts by its
// jobs, which is rarer and cheaper than threading commit outcomes back here.
func (e *EmbeddingEnqueuer) insertOwed(ctx context.Context, dbTx pgx.Tx, owed []owedEmbeddingJob, logAttrs ...any) error {
	if len(owed) == 0 {
		return nil
	}

	params := make([]river.InsertManyParams, len(owed))
	for i, job := range owed {
		params[i] = job.params
	}

	if _, err := e.inserter.InsertManyTx(ctx, dbTx, params); err != nil {
		for _, job := range owed {
			job.owner.recordEnqueueFailed(ctx)
		}

		slog.ErrorContext(ctx, "embedding: enqueue failed, write rolled back", append(logAttrs, "error", err)...)

		return fmt.Errorf("enqueue embedding jobs: %w", err)
	}

	for _, job := range owed {
		job.owner.recordEnqueued(ctx)
	}

	slog.InfoContext(ctx, "embedding: jobs enqueued", append(logAttrs, "jobs", len(params))...)

	return nil
}
