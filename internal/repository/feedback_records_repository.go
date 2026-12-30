// Package repository provides data access for feedback records.
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// uniqueViolationSQLState is the SQLSTATE Postgres reports for unique
// constraint violations (23505 unique_violation).
const uniqueViolationSQLState = "23505"

// numericOverflowSQLState (22003 numeric_value_out_of_range) fires when jsonb metadata carries a
// number that does not fit Postgres numeric — e.g. `{"n":1e1000000}`, fifteen bytes of perfectly
// valid JSON. The storable_json request validator cannot see this class: it is a range property of
// the parsed number, not of the bytes. Metadata is the only place it can originate on these
// queries — value_number is float8, and every Go float64 fits float8 — so the error is mapped to a
// metadata validation failure rather than surfacing as an unmapped 500 (ENG-2745).
const numericOverflowSQLState = "22003"

// numericOverflowMessage is the invalid_params reason for the mapping above.
const numericOverflowMessage = "contains a number outside the storable range"

// FeedbackRecordsRepository handles data access for feedback records.
type FeedbackRecordsRepository struct {
	db *pgxpool.Pool
}

// NewFeedbackRecordsRepository creates a new feedback records repository.
func NewFeedbackRecordsRepository(db *pgxpool.Pool) *FeedbackRecordsRepository {
	return &FeedbackRecordsRepository{db: db}
}

// feedbackRecordColumns is the canonical SELECT/RETURNING column list for a
// FeedbackRecord, in the exact order scanFeedbackRecord reads it. Together they are
// the single source of truth for materializing a FeedbackRecord, so column order
// and scan order cannot drift across the Create/Get/List/Update read paths (a
// silent runtime scan error otherwise). It excludes derived rows like embeddings.
//
// NOTE: the taxonomy node-records query (taxonomy_repository.go) carries a parallel,
// fr.-qualified copy of this list for its JOIN — keep that list, this const, and
// scanFeedbackRecord in sync. (Follow-up: derive the qualified list from this const.)
const feedbackRecordColumns = `id, collected_at, created_at, updated_at,
	source_type, source_id, source_name,
	field_id, field_label, field_type, field_group_id, field_group_label,
	value_text, value_id, value_number, value_boolean, value_date,
	metadata, language, user_id, tenant_id, submission_id,
	value_text_translated, translation_lang_key,
	sentiment, sentiment_score,
	emotions`

// scanFeedbackRecord materializes a FeedbackRecord from a row, in the exact column order of
// feedbackRecordColumns above. It lives beside that const so the SELECT/RETURNING order and
// the scan order can never drift. Shared with the taxonomy repository (same package).
func scanFeedbackRecord(row scanner) (*models.FeedbackRecord, error) {
	var record models.FeedbackRecord
	// emotions (text[]) scans into a []string, then maps to []EmotionValue below: a NULL array
	// yields a nil slice, so record.Emotions stays nil (not enriched); a populated array is
	// converted. Using []string sidesteps driver scanning into a named-element slice type.
	var emotions []string
	if err := row.Scan(
		&record.ID,
		&record.CollectedAt,
		&record.CreatedAt,
		&record.UpdatedAt,
		&record.SourceType,
		&record.SourceID,
		&record.SourceName,
		&record.FieldID,
		&record.FieldLabel,
		&record.FieldType,
		&record.FieldGroupID,
		&record.FieldGroupLabel,
		&record.ValueText,
		&record.ValueID,
		&record.ValueNumber,
		&record.ValueBoolean,
		&record.ValueDate,
		&record.Metadata,
		&record.Language,
		&record.UserID,
		&record.TenantID,
		&record.SubmissionID,
		&record.ValueTextTranslated,
		&record.TranslationLangKey,
		&record.Sentiment,
		&record.SentimentScore,
		&emotions,
	); err != nil {
		return nil, fmt.Errorf("scan feedback record: %w", err)
	}

	if emotions != nil {
		values := make([]models.EmotionValue, len(emotions))
		for i, label := range emotions {
			values[i] = models.EmotionValue(label)
		}

		record.Emotions = &values
	}

	return &record, nil
}

// Create inserts a new feedback record. hook (optional) runs inside the same transaction after the
// insert, so the jobs it enqueues commit with the record or not at all (see RecordWriteHook).
func (r *FeedbackRecordsRepository) Create(
	ctx context.Context, req *models.CreateFeedbackRecordRequest, hook RecordWriteHook,
) (*models.FeedbackRecord, error) {
	collectedAt := time.Now()
	if req.CollectedAt != nil {
		collectedAt = *req.CollectedAt
	}

	// The tenant is known up front, so gate the insert on the shared tenant
	// write lock in the statement itself. Without a hook this is one round trip
	// in the statement's implicit transaction; with one, the transaction-scoped
	// lock is held until the hook's work commits too. Either way zero rows means
	// the lock was refused (purge in progress).
	const lockKeyParam = 20 // $20, after the 19 inserted columns

	query := `
		INSERT INTO feedback_records (
			collected_at, source_type, source_id, source_name,
			field_id, field_label, field_type, field_group_id, field_group_label,
			value_text, value_number, value_boolean, value_date,
			metadata, language, user_id, tenant_id, submission_id, value_id
		)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19
		WHERE ` + tenantWriteLockGate(lockKeyParam) + `
		RETURNING ` + feedbackRecordColumns

	args := []any{
		collectedAt, req.SourceType, req.SourceID, req.SourceName,
		req.FieldID, req.FieldLabel, req.FieldType, req.FieldGroupID, req.FieldGroupLabel,
		req.ValueText, req.ValueNumber, req.ValueBoolean, req.ValueDate,
		req.Metadata, req.Language, req.UserID, req.TenantID, req.SubmissionID, req.ValueID,
		TenantWriteLockKey(req.TenantID),
	}

	if hook == nil {
		record, err := scanFeedbackRecord(r.db.QueryRow(ctx, query, args...))
		if err != nil {
			return nil, mapCreateError(err)
		}

		return record, nil
	}

	var record *models.FeedbackRecord

	// No tenant IDs: the gated INSERT takes the shared lock itself, saving a round trip.
	err := withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		created, err := scanFeedbackRecord(dbTx.QueryRow(ctx, query, args...))
		if err != nil {
			return mapCreateError(err)
		}

		if err := runRecordWriteHook(ctx, dbTx, hook, created, nil); err != nil {
			return err
		}

		record = created

		return nil
	})
	if err != nil {
		return nil, err
	}

	return record, nil
}

// BatchRecordWriteHook runs inside the batch create's transaction after the insert, before the
// commit, with every record the batch created (never the duplicates). Returning an error rolls the
// whole batch back. See RecordWriteHook for why derived work is enqueued here.
type BatchRecordWriteHook func(ctx context.Context, tx pgx.Tx, created []*models.FeedbackRecord) error

// BatchCreateOutcome is the outcome of one requested record: the row this batch inserted, or the
// row that already held its (tenant_id, submission_id, field_id).
type BatchCreateOutcome struct {
	Record  *models.FeedbackRecord
	Created bool
}

// batchCreateAttempts bounds how often CreateBatch re-runs its transaction when a conflicting row
// is deleted between the insert and the lookup of existing rows. That needs a concurrent delete of
// the exact record within one transaction's lifetime, so a second attempt practically always wins.
const batchCreateAttempts = 2

// errBatchDuplicateVanished reports that a row the insert conflicted with was gone by the time
// CreateBatch read it back: deleted concurrently. The transaction is retried.
var errBatchDuplicateVanished = errors.New("batch create: conflicting feedback record deleted concurrently")

// errBatchMixedTenants reports a batch request whose tenant is not the batch's.
var errBatchMixedTenants = errors.New("batch create: request tenant differs from the batch tenant")

// errBatchForeignTenantRow reports a row of another tenant in the duplicate lookup: a broken
// tenant scope, never data a caller may see.
var errBatchForeignTenantRow = errors.New("batch create: duplicate lookup returned another tenant's record")

// batchCreateInsertSQL inserts every record of a batch in one statement. The arrays are parallel,
// one element per record; the tenant is a scalar because a batch belongs to one tenant. Element
// types match the target columns: timestamptz arrays, so a time.Time is stored as the same instant
// Create stores (a timestamp array would drop the offset and reinterpret the wall clock in the
// session time zone); field_type and metadata are sent as text and cast, since pgx has no codec
// for an array of a custom enum. A row whose (tenant_id, submission_id, field_id) already exists
// is skipped, not an error.
//
// Rows are inserted in natural-key order, not request order. ON CONFLICT waits on a concurrent
// transaction's uncommitted row with the same key; two overlapping batches that locked their keys
// in different orders would wait on each other and deadlock. One global order makes that cycle
// impossible. CreateBatch maps the RETURNING rows back to request order by key.
const batchCreateInsertSQL = `
	INSERT INTO feedback_records (
		collected_at, source_type, source_id, source_name,
		field_id, field_label, field_type, field_group_id, field_group_label,
		value_text, value_number, value_boolean, value_date,
		metadata, language, user_id, tenant_id, submission_id, value_id
	)
	SELECT
		r.collected_at, r.source_type, r.source_id, r.source_name,
		r.field_id, r.field_label, r.field_type::field_type_enum, r.field_group_id, r.field_group_label,
		r.value_text, r.value_number, r.value_boolean, r.value_date,
		r.metadata::jsonb, r.language, r.user_id, $18::text, r.submission_id, r.value_id
	FROM unnest(
		$1::timestamptz[], $2::text[], $3::text[], $4::text[],
		$5::text[], $6::text[], $7::text[], $8::text[], $9::text[],
		$10::text[], $11::float8[], $12::bool[], $13::timestamptz[],
		$14::text[], $15::text[], $16::text[], $17::text[], $19::text[]
	) AS r(
		collected_at, source_type, source_id, source_name,
		field_id, field_label, field_type, field_group_id, field_group_label,
		value_text, value_number, value_boolean, value_date,
		metadata, language, user_id, submission_id, value_id
	)
	ORDER BY r.submission_id, r.field_id
	ON CONFLICT (tenant_id, submission_id, field_id) DO NOTHING
	RETURNING ` + feedbackRecordColumns

// batchCreateExistingSQL reads the rows a batch insert skipped, by their natural key. Written as
// a join from the keys so the plan is one probe of the (tenant_id, submission_id, field_id) unique
// index per key, whatever the plan cache decides about a semi-join; the key columns are aliased so
// they cannot shadow feedbackRecordColumns.
const batchCreateExistingSQL = `
	SELECT ` + feedbackRecordColumns + `
	FROM unnest($2::text[], $3::text[]) AS k(key_submission_id, key_field_id)
	JOIN feedback_records
		ON tenant_id = $1 AND submission_id = k.key_submission_id AND field_id = k.key_field_id`

// batchRecordKey is a record's natural key within its tenant.
type batchRecordKey struct {
	submissionID string
	fieldID      string
}

// CreateBatch inserts every request in one transaction that holds the tenant's shared write lock,
// skipping each request whose (tenant_id, submission_id, field_id) already exists, and returns one
// outcome per request in request order. Every request must carry tenantID, and no two requests may
// share a (submission_id, field_id): the service validates both. hook (optional) runs in the same
// transaction with the created records, so the jobs it enqueues commit with them or not at all.
//
// A tenant under purge fails the whole batch with *huberrors.TenantWriteConflictError and writes
// nothing.
func (r *FeedbackRecordsRepository) CreateBatch(
	ctx context.Context, tenantID string, reqs []models.CreateFeedbackRecordRequest, hook BatchRecordWriteHook,
) ([]BatchCreateOutcome, error) {
	// The insert writes the batch's tenant, not each request's: a request of another tenant would be
	// written into this one, so it is a caller bug that fails before anything runs.
	for i := range reqs {
		if reqs[i].TenantID != tenantID {
			return nil, fmt.Errorf("%w: request %d", errBatchMixedTenants, i)
		}
	}

	args := batchCreateArgs(tenantID, reqs, time.Now())

	var (
		outcomes []BatchCreateOutcome
		err      error
	)

	for range batchCreateAttempts {
		outcomes, err = r.createBatchOnce(ctx, tenantID, reqs, args, hook)
		if !errors.Is(err, errBatchDuplicateVanished) {
			break
		}
	}

	if err == nil {
		return outcomes, nil
	}

	if errors.Is(err, errBatchDuplicateVanished) {
		// Retryable, like every concurrent-write refusal: resending the batch unchanged creates the
		// deleted records afresh. `conflict` would tell clients the request can never succeed.
		return nil, huberrors.NewTenantWriteConflictError(
			"feedback records in this batch were deleted concurrently; retry the request")
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == numericOverflowSQLState {
		return nil, r.locateMetadataOverflow(ctx, reqs)
	}

	return nil, err
}

// readSkippedBatchRecords reads, inside the batch's transaction, the existing rows for every
// request the insert skipped. Under READ COMMITTED this statement sees every row the insert
// conflicted with, including one committed by a concurrent transaction the insert waited on.
func readSkippedBatchRecords(
	ctx context.Context, dbTx tenantWriteTx, tenantID string,
	reqs []models.CreateFeedbackRecordRequest, created map[batchRecordKey]*models.FeedbackRecord,
) (map[batchRecordKey]*models.FeedbackRecord, error) {
	if len(created) == len(reqs) {
		return map[batchRecordKey]*models.FeedbackRecord{}, nil
	}

	submissionIDs := make([]string, 0, len(reqs)-len(created))
	fieldIDs := make([]string, 0, len(reqs)-len(created))

	for i := range reqs {
		if _, ok := created[batchRecordKey{reqs[i].SubmissionID, reqs[i].FieldID}]; !ok {
			submissionIDs = append(submissionIDs, reqs[i].SubmissionID)
			fieldIDs = append(fieldIDs, reqs[i].FieldID)
		}
	}

	rows, err := dbTx.Query(ctx, batchCreateExistingSQL, tenantID, submissionIDs, fieldIDs)
	if err != nil {
		return nil, fmt.Errorf("read existing feedback records: %w", err)
	}

	records, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*models.FeedbackRecord, error) {
		return scanFeedbackRecord(row)
	})
	if err != nil {
		return nil, fmt.Errorf("read existing feedback records: %w", err)
	}

	return indexExistingBatchRecords(tenantID, records)
}

// indexExistingBatchRecords keys the rows read for a batch's skipped requests by natural key. The
// query is scoped to tenantID; a row of another tenant here would answer a duplicate with someone
// else's record, so it fails the write rather than being trusted or skipped.
func indexExistingBatchRecords(
	tenantID string, records []*models.FeedbackRecord,
) (map[batchRecordKey]*models.FeedbackRecord, error) {
	existing := make(map[batchRecordKey]*models.FeedbackRecord, len(records))
	for _, record := range records {
		if record.TenantID != tenantID {
			return nil, errBatchForeignTenantRow
		}

		existing[batchRecordKey{record.SubmissionID, record.FieldID}] = record
	}

	return existing, nil
}

// batchCreateArgs builds the parallel arrays batchCreateInsertSQL reads. Every record without a
// collected_at gets the same now, as a single create would have within the same instant.
func batchCreateArgs(tenantID string, reqs []models.CreateFeedbackRecordRequest, now time.Time) []any {
	count := len(reqs)
	collectedAt := make([]time.Time, count)
	sourceType := make([]string, count)
	sourceID := make([]*string, count)
	sourceName := make([]*string, count)
	fieldID := make([]string, count)
	fieldLabel := make([]*string, count)
	fieldType := make([]string, count)
	fieldGroupID := make([]*string, count)
	fieldGroupLabel := make([]*string, count)
	valueText := make([]*string, count)
	valueNumber := make([]*float64, count)
	valueBoolean := make([]*bool, count)
	valueDate := make([]*time.Time, count)
	metadata := make([]*string, count)
	language := make([]*string, count)
	userID := make([]*string, count)
	submissionID := make([]string, count)
	valueID := make([]*string, count)

	for i := range reqs {
		req := &reqs[i]

		collectedAt[i] = now
		if req.CollectedAt != nil {
			collectedAt[i] = *req.CollectedAt
		}

		sourceType[i] = req.SourceType
		sourceID[i] = req.SourceID
		sourceName[i] = req.SourceName
		fieldID[i] = req.FieldID
		fieldLabel[i] = req.FieldLabel
		fieldType[i] = string(req.FieldType)
		fieldGroupID[i] = req.FieldGroupID
		fieldGroupLabel[i] = req.FieldGroupLabel
		valueText[i] = req.ValueText
		valueNumber[i] = req.ValueNumber
		valueBoolean[i] = req.ValueBoolean
		valueDate[i] = req.ValueDate
		metadata[i] = metadataText(req.Metadata)
		language[i] = req.Language
		userID[i] = req.UserID
		submissionID[i] = req.SubmissionID
		valueID[i] = req.ValueID
	}

	return []any{
		collectedAt, sourceType, sourceID, sourceName,
		fieldID, fieldLabel, fieldType, fieldGroupID, fieldGroupLabel,
		valueText, valueNumber, valueBoolean, valueDate,
		metadata, language, userID, submissionID, tenantID, valueID,
	}
}

// metadataText is the text form of a metadata value for the ::jsonb cast; nil (absent) stays NULL,
// as it does on the single-record insert.
func metadataText(metadata json.RawMessage) *string {
	if metadata == nil {
		return nil
	}

	text := string(metadata)

	return &text
}

// mapCreateError translates a failed gated INSERT into the API's error vocabulary.
func mapCreateError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolationSQLState {
		return huberrors.NewConflictError("a feedback record with this tenant_id, submission_id, and field_id already exists")
	}

	if errors.As(err, &pgErr) && pgErr.Code == numericOverflowSQLState {
		return huberrors.NewValidationError("metadata", numericOverflowMessage)
	}

	if errors.Is(err, pgx.ErrNoRows) {
		return huberrors.NewTenantWriteConflictError("tenant data purge in progress for this tenant; retry later")
	}

	return fmt.Errorf("failed to create feedback record: %w", err)
}

// resolveFeedbackRecordTenant reads the tenant boundary of a feedback record
// inside the current transaction so the caller can acquire the tenant write
// lock before mutating. tenant_id is immutable on feedback records, so a
// plain read is race-free once the lock is held.
func resolveFeedbackRecordTenant(ctx context.Context, querier queryer, id uuid.UUID) (string, error) {
	var tenantID string

	err := querier.QueryRow(ctx, `SELECT tenant_id FROM feedback_records WHERE id = $1`, id).Scan(&tenantID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", huberrors.NewNotFoundError("feedback record", "feedback record not found")
		}

		return "", fmt.Errorf("resolve feedback record tenant: %w", err)
	}

	return tenantID, nil
}

// lockFeedbackRecordTenantShared resolves a feedback record's tenant boundary
// and acquires the shared tenant write lock for it, in that order, inside the
// current transaction. It is the single entry point for mutating a feedback
// record (or its derived rows, e.g. embeddings) by ID without racing a tenant
// data purge. Returns NotFound if the record is gone and a tenant write
// conflict if the tenant is under purge.
func lockFeedbackRecordTenantShared(ctx context.Context, dbTx tenantWriteTx, id uuid.UUID) (string, error) {
	tenantID, err := resolveFeedbackRecordTenant(ctx, dbTx, id)
	if err != nil {
		return "", err
	}

	if err := tryLockTenantsShared(ctx, dbTx, []string{tenantID}); err != nil {
		return "", err
	}

	return tenantID, nil
}

// GetByID retrieves a single feedback record by ID. Embedding is not selected (API/worker reads stay lean).
func (r *FeedbackRecordsRepository) GetByID(ctx context.Context, id uuid.UUID) (*models.FeedbackRecord, error) {
	query := `SELECT ` + feedbackRecordColumns + `
		FROM feedback_records
		WHERE id = $1`

	record, err := scanFeedbackRecord(r.db.QueryRow(ctx, query, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, huberrors.NewNotFoundError("feedback record", "feedback record not found")
		}

		return nil, fmt.Errorf("failed to get feedback record: %w", err)
	}

	return record, nil
}

// GetByIDForTenant reads only within the dispatched job's tenant boundary.
func (r *FeedbackRecordsRepository) GetByIDForTenant(ctx context.Context, id uuid.UUID, tenantID string) (*models.FeedbackRecord, error) {
	if tenantID == "" {
		return nil, huberrors.NewValidationError("tenant_id", "tenant id is required")
	}

	record, err := scanFeedbackRecord(r.db.QueryRow(ctx, `SELECT `+feedbackRecordColumns+`
		FROM feedback_records WHERE id = $1 AND tenant_id = $2`, id, tenantID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, huberrors.NewNotFoundError("feedback_record", "feedback record not found")
		}

		return nil, fmt.Errorf("get tenant feedback record: %w", err)
	}

	return record, nil
}

// guardValueTextCurrent verifies, atomically with the caller's enrichment write, that the
// record's current value_text still matches the content the caller's result was computed from —
// the concurrent-jobs race guard shared by the classify enrichments (the embedding write has its
// own sibling, guardEmbeddingSourceCurrent): of two overlapping jobs for one record, the one that
// read OLDER content lands its write LAST and would permanently attach a stale result — the
// NULL-rows-only backfills can never repair a wrong non-NULL value. Under a per-record advisory
// lock (the same key the embedding guard takes, so all enrichment writers for a record
// serialize) the current value_text is re-read and compared; a mismatch returns superseded — a
// benign skip, since the job holding the current content writes the row. A nil stillCurrent
// skips the guard (unconditional write).
func guardValueTextCurrent(
	ctx context.Context, dbTx tenantWriteTx, feedbackRecordID uuid.UUID,
	stillCurrent func(valueText *string) bool, superseded error,
) error {
	if stillCurrent == nil {
		return nil
	}

	if _, err := dbTx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, feedbackRecordID,
	); err != nil {
		return fmt.Errorf("lock feedback record for enrichment write: %w", err)
	}

	var valueText *string

	// FOR UPDATE row-locks the record until this write commits, so a concurrent PATCH Update
	// (which does not take the per-record advisory lock) cannot change value_text between this
	// re-read and the caller's UPDATE — closing the check-then-write window rather than narrowing it.
	err := dbTx.QueryRow(ctx,
		`SELECT value_text FROM feedback_records WHERE id = $1 FOR UPDATE`, feedbackRecordID,
	).Scan(&valueText)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return huberrors.NewNotFoundError("feedback record", "feedback record not found")
		}

		return fmt.Errorf("read feedback record content for enrichment write: %w", err)
	}

	if !stillCurrent(valueText) {
		return superseded
	}

	return nil
}

// SetTranslation stores the translated text and the target locale it was produced in
// for a feedback record. The write is scoped to the record's tenant via the shared
// tenant write lock (so it cannot race a tenant data purge) and does NOT publish a
// domain event: translation is a derived enrichment, not a record edit, and
// re-publishing would loop the enrichment pipeline. A missing record (deleted or
// purged between read and write) returns NotFound. translated may be nil.
//
// Setting a translation (translated != nil) is conditional: it lands only while langKey still
// equals the tenant's current EFFECTIVE target — its own target_language, or defaultLang
// (TRANSLATION_DEFAULT_LANGUAGE) when it has none — otherwise it returns
// huberrors.ErrTranslationSuperseded. This makes the write atomic w.r.t. a concurrent target
// change and immune to a stale settings-cache read, so an out-of-order stale-target job cannot
// clobber a newer translation.
//
// stillCurrent (optional) additionally guards BOTH paths against content churn: the record's
// current value_text is re-read atomically with the write and compared to the content the
// translation (or clear) was computed from; a mismatch returns ErrTranslationSuperseded so a job
// that read older text cannot land its result last and clobber a newer job's write (see
// guardValueTextCurrent). nil ⇒ no content guard.
//
// hook (optional) runs in the same transaction once the write has landed (never when it was
// superseded), with nil written/previous records; see RecordWriteHook.
func (r *FeedbackRecordsRepository) SetTranslation(
	ctx context.Context, feedbackRecordID uuid.UUID, translated *string, langKey, defaultLang string,
	stillCurrent func(valueText *string) bool, hook RecordWriteHook,
) error {
	return withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		// Translation rides the feedback record's tenant boundary; resolve and lock
		// it so the write cannot race a tenant data purge.
		if _, err := lockFeedbackRecordTenantShared(ctx, dbTx, feedbackRecordID); err != nil {
			return err
		}

		if err := guardValueTextCurrent(ctx, dbTx, feedbackRecordID, stillCurrent,
			huberrors.ErrTranslationSuperseded); err != nil {
			return err
		}

		// Clearing (translated == nil) nulls both columns regardless of the tenant's target
		// (a lang key has no meaning without a translation); only the content guard above can
		// skip it, so a clear enqueued for since-refilled text cannot drop a newer translation.
		if translated == nil {
			if _, err := dbTx.Exec(ctx, `
				UPDATE feedback_records
				SET value_text_translated = NULL, translation_lang_key = NULL, updated_at = NOW()
				WHERE id = $1`,
				feedbackRecordID,
			); err != nil {
				return fmt.Errorf("clear feedback record translation: %w", err)
			}

			// The record now has no translation and, with empty text, is owed none — so a marker
			// describing a failed attempt on the old text has nothing left to describe.
			if err := clearEnrichmentFailure(
				ctx, dbTx, feedbackRecordID, models.EnrichmentNameTranslation,
			); err != nil {
				return err
			}

			if err := clearEnrichmentFailure(
				ctx, dbTx, feedbackRecordID, models.EnrichmentNameTaxonomyEmbedding,
			); err != nil {
				return err
			}

			return runRecordWriteHook(ctx, dbTx, hook, nil, nil)
		}

		// Setting a translation persists only while langKey still equals the tenant's current
		// EFFECTIVE target — COALESCE(its own target_language, defaultLang $4). This keeps the
		// write atomic against a concurrent target change: a stale-target job (an older target
		// finishing after the tenant switched — including switching to the default by clearing
		// its own target) resolves a different effective target, matches no row, and no-ops
		// instead of clobbering the current value. The LEFT JOIN keeps a tenant with no settings
		// row writable under the default; NULLIF($4,'') makes an empty default never match, so
		// with no default configured a tenant with no target of its own is not written.
		tag, err := dbTx.Exec(ctx, `
			UPDATE feedback_records fr
			SET value_text_translated = $2, translation_lang_key = $3, updated_at = NOW()
			FROM (
				SELECT NULLIF(ts.settings->>'target_language', '') AS stored_target
				FROM feedback_records r
				LEFT JOIN tenant_settings ts ON ts.tenant_id = r.tenant_id
				WHERE r.id = $1
			) eff
			WHERE fr.id = $1
				AND COALESCE(eff.stored_target, NULLIF($4, '')) = $3`,
			feedbackRecordID, *translated, langKey, defaultLang,
		)
		if err != nil {
			return fmt.Errorf("set feedback record translation: %w", err)
		}

		// The record exists (locked above), so zero rows means the tenant's effective target no
		// longer equals langKey (it changed its own target, or cleared it and the default
		// differs): a newer-target write owns the row. Signal a benign skip.
		if tag.RowsAffected() == 0 {
			return huberrors.ErrTranslationSuperseded
		}

		if err := clearEnrichmentFailure(
			ctx, dbTx, feedbackRecordID, models.EnrichmentNameTranslation,
		); err != nil {
			return err
		}

		// A new translation changes the taxonomy embedding input. Clear any terminal marker from
		// the previous content so the new input is eligible for reconciliation if its re-embed
		// job later exhausts its attempts.
		if err := clearEnrichmentFailure(
			ctx, dbTx, feedbackRecordID, models.EnrichmentNameTaxonomyEmbedding,
		); err != nil {
			return err
		}

		return runRecordWriteHook(ctx, dbTx, hook, nil, nil)
	})
}

// SetSentiment stores or clears the sentiment label and score for a feedback record. The write
// is scoped to the record's tenant via the shared tenant write lock (so it cannot race a tenant
// data purge) and does NOT publish a domain event: sentiment is a derived enrichment, not a
// record edit, and re-publishing would loop the enrichment pipeline. A missing record (deleted
// or purged between read and write) returns NotFound.
//
// Sentiment has no per-tenant target that a settings change could invalidate (unlike
// SetTranslation's target guard), but it shares the content race: stillCurrent (optional)
// re-reads the record's value_text atomically with the write and compares it to the content the
// classification was computed from; a mismatch returns huberrors.ErrClassificationSuperseded so
// a job that read older text cannot land its label last over a newer job's write — a stale
// non-NULL label would escape the NULL-rows-only backfill forever (see guardValueTextCurrent).
// nil ⇒ unconditional write. Passing a nil sentiment clears both columns (e.g. when value_text
// was emptied); a non-nil sentiment sets both. The caller pairs label and score; the column
// CHECKs are the final guard.
func (r *FeedbackRecordsRepository) SetSentiment(
	ctx context.Context, feedbackRecordID uuid.UUID, sentiment *models.SentimentValue, score *float64,
	stillCurrent func(valueText *string) bool,
) error {
	// Encode the label as a plain nullable string for the driver: the column is a VARCHAR with a
	// CHECK, not a Postgres enum type.
	var label *string

	if sentiment != nil {
		text := string(*sentiment)
		label = &text
	}

	return withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		// Sentiment rides the feedback record's tenant boundary; resolve and lock it so the
		// write cannot race a tenant data purge.
		if _, err := lockFeedbackRecordTenantShared(ctx, dbTx, feedbackRecordID); err != nil {
			return err
		}

		if err := guardValueTextCurrent(ctx, dbTx, feedbackRecordID, stillCurrent,
			huberrors.ErrClassificationSuperseded); err != nil {
			return err
		}

		tag, err := dbTx.Exec(ctx, `
			UPDATE feedback_records
			SET sentiment = $2, sentiment_score = $3, updated_at = NOW()
			WHERE id = $1`,
			feedbackRecordID, label, score,
		)
		if err != nil {
			return fmt.Errorf("set feedback record sentiment: %w", err)
		}

		// The record was locked above, so zero rows means it was deleted between the lock and
		// this write: surface NotFound so the worker treats it as a benign skip (matches the
		// method's contract and the embedding/translation write paths).
		if tag.RowsAffected() == 0 {
			return huberrors.NewNotFoundError("feedback record", "feedback record not found")
		}

		return clearEnrichmentFailure(ctx, dbTx, feedbackRecordID, models.EnrichmentNameSentiment)
	})
}

// SetEmotions stores or clears the emotion labels for a feedback record. Like SetSentiment the
// write is tenant-write-locked (so it cannot race a tenant data purge), publishes no domain
// event (emotions is a derived enrichment), and takes the same optional stillCurrent content
// guard: a mismatch against the record's current value_text returns
// huberrors.ErrClassificationSuperseded instead of landing a stale label last (see
// guardValueTextCurrent); nil ⇒ unconditional write. Emotions are multi-label: an empty or nil
// slice clears the column (writes NULL), a non-empty slice replaces it. The caller validates
// label membership; the column CHECKs are the final guard. A missing record returns NotFound.
func (r *FeedbackRecordsRepository) SetEmotions(
	ctx context.Context, feedbackRecordID uuid.UUID, emotions []models.EmotionValue,
	stillCurrent func(valueText *string) bool,
) error {
	// Encode as a text[] for the driver (the column is text[], not a Postgres enum). An empty set
	// binds SQL NULL via an untyped-nil arg -- absence is NULL, and the non-empty CHECK rejects {},
	// so a typed-nil []string (whose NULL-vs-{} encoding is ambiguous) is deliberately avoided.
	var emotionsArg any

	if len(emotions) > 0 {
		labels := make([]string, len(emotions))
		for i, emotion := range emotions {
			labels[i] = string(emotion)
		}

		emotionsArg = labels
	}

	// A classifier result -- even an empty one -- means the record HAS been classified, so stamp
	// the completion marker. Without it an empty result is stored as a bare NULL and is
	// indistinguishable from "never classified", which pins the record in every pending count
	// forever (ENG-1670). Use ClearEmotions for the not-classified transition.
	return r.writeEmotions(ctx, feedbackRecordID, emotionsArg, true, stillCurrent)
}

// ClearEmotions removes a record's emotion enrichment AND its completion marker, returning it to
// the "not classified" state. Used when the source content is gone (an empty-content job clears
// rather than classifies), so the record is correctly excluded from progress counts instead of
// masquerading as classified-with-no-emotions.
func (r *FeedbackRecordsRepository) ClearEmotions(
	ctx context.Context, feedbackRecordID uuid.UUID, stillCurrent func(valueText *string) bool,
) error {
	return r.writeEmotions(ctx, feedbackRecordID, nil, false, stillCurrent)
}

// translationBackfillSelectSQL selects feedback records that need (re)translation: text
// fields with non-empty value_text whose EFFECTIVE target language differs from the stored
// translation_lang_key (never translated, or now stale). The effective target is the tenant's
// own target_language, falling back to $1 (the configured default) when the tenant has none;
// an empty $1 disables the fallback, so only tenants with their own target qualify. The first
// LEFT JOIN keeps tenants with no settings row eligible under a non-empty default. Callers
// append ordering / keyset / limit clauses (params $2+).
//
// Terminally-failed records are excluded, exactly as the reconciler's pending set excludes them.
// A terminal marker means the provider refused this text on structural grounds -- content policy,
// a refusal, input past the model's limit -- so it will refuse it again, and a target-language
// change would otherwise spend one provider call per permanently-failing record every time
// somebody edits the setting. Measured at 1517 wasted jobs in a 3000-record run. "Still needs
// translating" has to mean the same thing here as it does in the sweep, or the sweep's careful
// skip is undone by the next settings change. Clearing the marker is the retry endpoint's job.
const translationBackfillSelectSQL = `
	SELECT fr.id, COALESCE(NULLIF(ts.settings->>'target_language', ''), $1)
	FROM feedback_records fr
	LEFT JOIN tenant_settings ts ON ts.tenant_id = fr.tenant_id
	LEFT JOIN feedback_record_enrichment_failures f
		ON f.feedback_record_id = fr.id AND f.enrichment = '` + models.EnrichmentNameTranslation + `' AND f.terminal
	WHERE fr.field_type = 'text'
		AND fr.value_text IS NOT NULL AND btrim(fr.value_text) <> ''
		AND COALESCE(NULLIF(ts.settings->>'target_language', ''), $1) <> ''
		AND fr.translation_lang_key IS DISTINCT FROM COALESCE(NULLIF(ts.settings->>'target_language', ''), $1)
		AND f.feedback_record_id IS NULL`

// ListTranslationBackfillTargets returns one keyset page (fr.id > afterID, ordered by id, at
// most limit rows) of feedback records across all tenants that need (re)translation. Used by
// the one-off global backfill command. defaultLang is the fallback target for tenants with no
// target_language of their own ("" disables the fallback). Pass uuid.Nil as afterID for the
// first page.
func (r *FeedbackRecordsRepository) ListTranslationBackfillTargets(
	ctx context.Context, afterID uuid.UUID, limit int, defaultLang string,
) ([]models.TranslationBackfillTarget, error) {
	const query = translationBackfillSelectSQL + `
			AND fr.id > $2
		ORDER BY fr.id
		LIMIT $3`

	rows, err := r.db.Query(ctx, query, defaultLang, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("query translation backfill targets: %w", err)
	}

	return scanTranslationBackfillTargets(rows)
}

// ListTranslationBackfillTargetsForTenant returns one keyset page (fr.id > afterID, ordered
// by id, at most limit rows) of a single tenant's records that need (re)translation. The
// tenant filter + pagination let the settings-triggered backfill worker stream a large
// tenant without materializing every target at once. Pass uuid.Nil as afterID for the
// first page (every UUIDv7 id sorts after it).
func (r *FeedbackRecordsRepository) ListTranslationBackfillTargetsForTenant(
	ctx context.Context, tenantID string, afterID uuid.UUID, limit int, defaultLang string,
) ([]models.TranslationBackfillTarget, error) {
	const query = translationBackfillSelectSQL + `
			AND fr.tenant_id = $2
			AND fr.id > $3
		ORDER BY fr.id
		LIMIT $4`

	// defaultLang ($1) is the deployment fallback target: a tenant that cleared its own
	// target_language inherits it, so a settings-change backfill re-translates that tenant's
	// records to the default instead of no-opping. A tenant that set a new explicit target has
	// it stored, so the COALESCE in translationBackfillSelectSQL resolves to that target either way.
	rows, err := r.db.Query(ctx, query, defaultLang, tenantID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("query translation backfill targets for tenant: %w", err)
	}

	return scanTranslationBackfillTargets(rows)
}

// scanTranslationBackfillTargets collects (id, target_language) rows and closes rows.
func scanTranslationBackfillTargets(rows pgx.Rows) ([]models.TranslationBackfillTarget, error) {
	defer rows.Close()

	var targets []models.TranslationBackfillTarget

	for rows.Next() {
		var target models.TranslationBackfillTarget
		if err := rows.Scan(&target.FeedbackRecordID, &target.TargetLang); err != nil {
			return nil, fmt.Errorf("scan translation backfill target: %w", err)
		}

		targets = append(targets, target)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate translation backfill targets: %w", err)
	}

	return targets, nil
}

// classifyBackfillEligibleSQL is the shared eligibility for a classify (sentiment/emotions)
// backfill: an open-text field with content. Each per-type caller appends its own "<column> IS
// NULL" predicate plus the keyset/order/limit — the column predicates are hardcoded constants,
// never user input.
const classifyBackfillEligibleSQL = `
	SELECT id FROM feedback_records
	WHERE field_type = 'text' AND value_text IS NOT NULL AND btrim(value_text) <> ''`

const sentimentBackfillSelectSQL = classifyBackfillEligibleSQL + `
		AND sentiment IS NULL
		AND id > $1
	ORDER BY id
	LIMIT $2`

// Both NULL checks are required. emotions IS NULL alone would re-send every record whose
// classification legitimately found no emotion (stored as NULL) to the provider on every run;
// emotions_classified_at IS NULL alone would re-classify rows enriched before that column existed
// (migration 020). Together they select exactly the records never classified. Migration 020 also
// realigned the 016 partial index to this same pair, so BOTH checks are served by the index instead
// of the marker being re-checked as a post-filter -- and so a classified-empty row (which keeps
// emotions NULL forever) leaves the index instead of being retained in it permanently.
const emotionsBackfillSelectSQL = classifyBackfillEligibleSQL + `
		AND emotions IS NULL
		AND emotions_classified_at IS NULL
		AND id > $1
	ORDER BY id
	LIMIT $2`

// ListSentimentBackfillTargets returns one keyset page (id > afterID, ordered by id, at most limit
// rows) of eligible text records whose sentiment is not yet set. Used by the one-off classify
// backfill. Pass uuid.Nil as afterID for the first page (every UUIDv7 id sorts after it).
func (r *FeedbackRecordsRepository) ListSentimentBackfillTargets(
	ctx context.Context, afterID uuid.UUID, limit int,
) ([]uuid.UUID, error) {
	rows, err := r.db.Query(ctx, sentimentBackfillSelectSQL, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("query sentiment backfill targets: %w", err)
	}

	return scanBackfillTargetIDs(rows, "sentiment")
}

// ListEmotionsBackfillTargets returns one keyset page of eligible text records whose emotions are
// not yet set. Pass uuid.Nil as afterID for the first page.
func (r *FeedbackRecordsRepository) ListEmotionsBackfillTargets(
	ctx context.Context, afterID uuid.UUID, limit int,
) ([]uuid.UUID, error) {
	rows, err := r.db.Query(ctx, emotionsBackfillSelectSQL, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("query emotions backfill targets: %w", err)
	}

	return scanBackfillTargetIDs(rows, "emotions")
}

// scanBackfillTargetIDs collects id rows and closes rows; name labels any error.
func scanBackfillTargetIDs(rows pgx.Rows, name string) ([]uuid.UUID, error) {
	defer rows.Close()

	var ids []uuid.UUID

	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan %s backfill target: %w", name, err)
		}

		ids = append(ids, id)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s backfill targets: %w", name, err)
	}

	return ids, nil
}

// filterQueryArgs runs a filtered list or count on the unnamed prepared statement instead of pgx's
// default named one, so Postgres plans every execution with its actual parameter values.
//
// A named statement is planned generically from its sixth execution on a connection whenever the
// generic plan's estimated cost looks no worse than the custom ones, and a generic plan cannot see
// which tenant or how narrow a time window it is serving. On a large tenant among many small ones
// that turns an updated_since sync (ENG-3420) from an index scan of the matching rows into a walk of
// the tenant's ordering index that discards nearly everything: under 1 ms for the first five calls,
// ~15 ms from the sixth, on a local 200k-row tenant. Every filter on these endpoints is skewed by
// tenant size the same way, so the mode covers list, cursor pages and count alike. The cost is a
// plan per execution; it stays one round trip once pgx has cached the statement's description
// (the first execution of each query text on a connection takes two, as with the default mode).
func filterQueryArgs(args []any) []any {
	return append([]any{pgx.QueryExecModeCacheDescribe}, args...)
}

// Count returns the number of feedback records matching the given filters.
func (r *FeedbackRecordsRepository) Count(
	ctx context.Context, filters *models.ListFeedbackRecordsFilters,
) (int, error) {
	query, args, err := buildCountQuery(filters)
	if err != nil {
		return 0, err
	}

	var count int
	if err := r.db.QueryRow(ctx, query, filterQueryArgs(args)...).Scan(&count); err != nil {
		return 0, fmt.Errorf("query feedback records count: %w", err)
	}

	return count, nil
}

// buildCountQuery constructs the SELECT COUNT(*) query and args from filters.
// Extracted for testability; shares buildFilterConditions with List, so a count always describes
// exactly the set the list would return. Sort has no bearing on a COUNT(*).
func buildCountQuery(filters *models.ListFeedbackRecordsFilters) (string, []any, error) {
	whereClause, args, err := buildFilterConditions(filters)
	if err != nil {
		return "", nil, err
	}

	return "SELECT COUNT(*) FROM feedback_records" + whereClause, args, nil
}

const feedbackRecordsListSelect = `SELECT ` + feedbackRecordColumns + `
		FROM feedback_records
	`

// List retrieves feedback records with optional filters. Embedding is not selected (API reads stay lean).
// Fetches limit+1 as sentinel to determine hasMore; returns trimmed slice and hasMore.
func (r *FeedbackRecordsRepository) List(
	ctx context.Context, filters *models.ListFeedbackRecordsFilters,
) ([]models.FeedbackRecord, bool, error) {
	ordering, err := resolveListOrdering(filters)
	if err != nil {
		return nil, false, err
	}

	query := feedbackRecordsListSelect

	whereClause, args, err := buildFilterConditions(filters)
	if err != nil {
		return nil, false, err
	}

	query += whereClause
	argCount := len(args) + 1

	query += ordering.orderByClause()

	limit := filters.Limit
	if limit <= 0 {
		limit = 100
	}

	query += fmt.Sprintf(" LIMIT $%d", argCount)

	args = append(args, limit+1)

	records, err := r.fetchFeedbackRecords(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}

	hasMore := len(records) > limit
	if hasMore {
		records = records[:limit]
	}

	return records, hasMore, nil
}

// ListAfterCursor retrieves feedback records after the given keyset cursor.
//
// cursorValue is the previous page's last row read from the column the listing is sorted by, so
// the caller and this predicate must agree on the ordering — which they do, because both derive it
// from the same filters. The cursor represents the last row of the previous page.
// Fetches limit+1 as sentinel to determine hasMore; returns trimmed slice and hasMore.
func (r *FeedbackRecordsRepository) ListAfterCursor(
	ctx context.Context, filters *models.ListFeedbackRecordsFilters, cursorValue time.Time, cursorID uuid.UUID,
) ([]models.FeedbackRecord, bool, error) {
	ordering, err := resolveListOrdering(filters)
	if err != nil {
		return nil, false, err
	}

	query := feedbackRecordsListSelect

	whereClause, args, err := buildFilterConditions(filters)
	if err != nil {
		return nil, false, err
	}

	query += whereClause

	argTime := len(args) + 1
	argID := len(args) + 2 //nolint:mnd // second keyset param

	// Always " AND ": buildFilterConditions fails closed without a tenant, so it either returns an
	// error or a clause that already contains at least the tenant predicate — never an empty one.
	// Pinned by TestListAfterCursor_AlwaysAndsOntoTheTenantClause, so this cannot silently become
	// invalid SQL.
	query += " AND " + ordering.keysetPredicate(argTime, argID)

	args = append(args, cursorValue, cursorID)
	argCount := len(args) + 1

	query += ordering.orderByClause()

	limit := filters.Limit
	if limit <= 0 {
		limit = 100
	}

	query += fmt.Sprintf(" LIMIT $%d", argCount)

	args = append(args, limit+1)

	records, err := r.fetchFeedbackRecords(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}

	hasMore := len(records) > limit
	if hasMore {
		records = records[:limit]
	}

	return records, hasMore, nil
}

// buildUpdateQuery builds an UPDATE query with SET clause and arguments.
// Returns the query string, arguments, and a boolean indicating if any updates were provided.
//
// updated_at is stamped from the database clock (NOW()), the same clock every enrichment write and
// the insert default use. updated_since (ENG-3420) compares that column against a caller's
// watermark, so one writer on a pod's clock would let that pod's skew hide its edits from an
// incremental extraction.
func buildUpdateQuery(
	req *models.UpdateFeedbackRecordRequest, id uuid.UUID,
) (query string, args []any, hasUpdates bool) {
	var updates []string

	argCount := 1

	// Placeholders for value_text / language, captured so the stale-translation clear below can
	// compare the pre-update column to the new value (0 = the field is not in this update).
	valueTextArg, languageArg := 0, 0

	if req.ValueText != nil {
		valueTextArg = argCount
		updates = append(updates, fmt.Sprintf("value_text = $%d", argCount))
		args = append(args, *req.ValueText)
		argCount++
	}

	// value_id, value_number, value_boolean, value_date and user_id are RFC 7396 members: present
	// with a value sets the column, present with an explicit null binds a nil pointer, which pgx
	// writes as SQL NULL (ENG-8151). They are plain caller-supplied fields (not enrichment sources),
	// so they are set directly and do not participate in the stale-enrichment clears below.
	if req.ValueID.Present {
		updates = append(updates, fmt.Sprintf("value_id = $%d", argCount))
		args = append(args, req.ValueID.Value)
		argCount++
	}

	if req.ValueNumber.Present {
		updates = append(updates, fmt.Sprintf("value_number = $%d", argCount))
		args = append(args, req.ValueNumber.Value)
		argCount++
	}

	if req.ValueBoolean.Present {
		updates = append(updates, fmt.Sprintf("value_boolean = $%d", argCount))
		args = append(args, req.ValueBoolean.Value)
		argCount++
	}

	if req.ValueDate.Present {
		updates = append(updates, fmt.Sprintf("value_date = $%d", argCount))
		args = append(args, req.ValueDate.Value)
		argCount++
	}

	if req.Metadata != nil {
		updates = append(updates, fmt.Sprintf("metadata = $%d", argCount))
		args = append(args, req.Metadata)
		argCount++
	}

	if req.Language != nil {
		languageArg = argCount
		updates = append(updates, fmt.Sprintf("language = $%d", argCount))
		args = append(args, *req.Language)
		argCount++
	}

	if req.UserID.Present {
		updates = append(updates, fmt.Sprintf("user_id = $%d", argCount))
		args = append(args, req.UserID.Value)
		argCount++
	}

	// Clear now-stale enrichment outputs, but only when the field they derive from ACTUALLY
	// changes: the bare column on the RHS of an UPDATE ... SET is the pre-update value, so each
	// CASE compares old vs new and clears only on a real change. This keeps a client re-sending an
	// unchanged value from wiping a valid enrichment, while a real change NULLs the output — which
	// both re-triggers enrichment via the update event and (for translation) makes the row a
	// backfill target (translation_lang_key NULL IS DISTINCT FROM the tenant target), so a missed
	// or finally-failed re-enrichment is still recovered by a later backfill. The value_text
	// comparison trims ASCII whitespace, approximating the enrichment content hash's
	// strings.TrimSpace: a whitespace-only edit must not count as a content change, or it would
	// clear an output the pipeline considers current. (Unicode-whitespace-only and NFC-only
	// differences still count as changes here — exotic, and only transiently wrong: the update
	// event re-enriches them.) Reuses the existing value_text / language placeholders, so it
	// consumes none of its own.
	//
	// Each output's trigger set MIRRORS its provider's `triggers` (internal/service/*_provider.go):
	// sentiment and emotions depend on value_text alone; translation on value_text OR language.
	// Keep the two in sync — TestBuildUpdateQuery_ClearsStaleEnrichmentOnContentChange guards it.
	// The embedding is a separate search-index table. Nonempty edits use the worker's atomic
	// overwrite; empty answers are cleared synchronously after the update below.
	var valueTextChanged, languageChanged string
	if valueTextArg != 0 {
		valueTextChanged = fmt.Sprintf(
			`btrim(coalesce(value_text, ''), E' \t\r\n') IS DISTINCT FROM btrim(coalesce($%d, ''), E' \t\r\n')`,
			valueTextArg)
	}

	if languageArg != 0 {
		// language is a varchar column, so SET language = $N coerces the param to varchar. The
		// comparison must cast to varchar too: a bare `language IS DISTINCT FROM $N` resolves via
		// the text operator and pins the shared placeholder to text, which conflicts with the
		// varchar assignment and fails with "inconsistent types deduced for parameter" (42P08).
		languageChanged = fmt.Sprintf("language IS DISTINCT FROM $%d::varchar", languageArg)
	}

	// Translation is invalidated by a text OR language change; sentiment/emotions by text alone.
	if translationCond := joinOr(valueTextChanged, languageChanged); translationCond != "" {
		updates = append(updates,
			clearColumnWhen("value_text_translated", translationCond),
			clearColumnWhen("translation_lang_key", translationCond),
		)
	}

	if valueTextChanged != "" {
		updates = append(updates,
			clearColumnWhen("sentiment", valueTextChanged),
			clearColumnWhen("sentiment_score", valueTextChanged),
			clearColumnWhen("emotions", valueTextChanged),
			// The completion marker must be cleared with the value it describes, otherwise an
			// edited record keeps counting as classified while its emotions are gone (ENG-1670).
			clearColumnWhen("emotions_classified_at", valueTextChanged),
		)
	}

	if len(updates) == 0 {
		return "", nil, false
	}

	updates = append(updates, "updated_at = NOW()")

	args = append(args, id)

	// tenant_id is appended by the caller after resolving the row's tenant
	// boundary inside the tenant write transaction.
	query = fmt.Sprintf(`
		UPDATE feedback_records
		SET %s
		WHERE id = $%d AND tenant_id = $%d
		RETURNING `+feedbackRecordColumns,
		strings.Join(updates, ", "), argCount, argCount+1)

	return query, args, true
}

// clearColumnWhen builds a SET assignment that nulls col when cond holds and otherwise preserves
// col's pre-update value (the bare column on the RHS is the old value). cond must reference only
// already-bound placeholders, so the clear consumes no new args.
func clearColumnWhen(col, cond string) string {
	return col + " = CASE WHEN " + cond + " THEN NULL ELSE " + col + " END"
}

// joinOr joins the non-empty predicates with OR, returning "" when none are present.
func joinOr(conds ...string) string {
	nonEmpty := make([]string, 0, len(conds))

	for _, c := range conds {
		if c != "" {
			nonEmpty = append(nonEmpty, c)
		}
	}

	return strings.Join(nonEmpty, " OR ")
}

// Update updates an existing feedback record. Only value fields, metadata, language, and user_id
// can be updated. It returns both the updated row and the pre-update ("previous") row so the
// caller can compute the fields that ACTUALLY changed against state consistent with this write:
// the previous snapshot is read FOR UPDATE inside the same transaction as the write, so a
// concurrent Update cannot change the row between the read and the write and make the diff stale.
//
// hook (optional) runs in the same transaction with the updated and previous rows; it is not
// called when the request sets no fields (nothing is written). See RecordWriteHook.
func (r *FeedbackRecordsRepository) Update(
	ctx context.Context, id uuid.UUID, req *models.UpdateFeedbackRecordRequest, hook RecordWriteHook,
) (updated, previous *models.FeedbackRecord, err error) {
	query, args, hasUpdates := buildUpdateQuery(req, id)
	if !hasUpdates {
		// No write happens, so no tenant write lock is needed; nothing changed, so the previous
		// state is the current row.
		record, getErr := r.GetByID(ctx, id)

		return record, record, getErr
	}

	err = withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		tenantID, lockErr := lockFeedbackRecordTenantShared(ctx, dbTx, id)
		if lockErr != nil {
			return lockErr
		}

		// Capture the pre-update row atomically and row-locked (FOR UPDATE) so the caller's
		// changed-field diff reflects exactly the state this write replaces — not a snapshot taken
		// before the lock, which a concurrent Update could invalidate (dropping or inventing
		// downstream webhook/enrichment triggers).
		prev, prevErr := scanFeedbackRecord(dbTx.QueryRow(ctx,
			`SELECT `+feedbackRecordColumns+` FROM feedback_records WHERE id = $1 AND tenant_id = $2 FOR UPDATE`,
			id, tenantID))
		if prevErr != nil {
			if errors.Is(prevErr, pgx.ErrNoRows) {
				return huberrors.NewNotFoundError("feedback record", "feedback record not found")
			}

			return fmt.Errorf("failed to read feedback record before update: %w", prevErr)
		}

		scanned, scanErr := scanFeedbackRecord(dbTx.QueryRow(ctx, query, append(args, tenantID)...))
		if scanErr != nil {
			if errors.Is(scanErr, pgx.ErrNoRows) {
				return huberrors.NewNotFoundError("feedback record", "feedback record not found")
			}

			var pgErr *pgconn.PgError
			if errors.As(scanErr, &pgErr) && pgErr.Code == numericOverflowSQLState {
				return huberrors.NewValidationError("metadata", numericOverflowMessage)
			}

			return fmt.Errorf("failed to update feedback record: %w", scanErr)
		}

		// A removed answer has no embeddable input. Clear its search and taxonomy vectors
		// in this transaction, including when the embedding queue has not started because
		// provider preflight is down. The worker's write-time source guard prevents an
		// in-flight request from restoring a vector for the old text after this commit.
		if req.ValueText != nil && strings.TrimSpace(*req.ValueText) == "" {
			_, clearErr := dbTx.Exec(ctx, `DELETE FROM embeddings WHERE feedback_record_id = $1
				AND EXISTS (SELECT 1 FROM feedback_records WHERE id = $1 AND tenant_id = $2)`, id, tenantID)
			if clearErr != nil {
				return fmt.Errorf("clear embeddings for empty feedback record: %w", clearErr)
			}
		}

		if err := runRecordWriteHook(ctx, dbTx, hook, scanned, prev); err != nil {
			return err
		}

		updated = scanned
		previous = prev

		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	return updated, previous, nil
}

// Delete removes a feedback record.
func (r *FeedbackRecordsRepository) Delete(ctx context.Context, id uuid.UUID) error {
	return withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		tenantID, err := lockFeedbackRecordTenantShared(ctx, dbTx, id)
		if err != nil {
			return err
		}

		result, err := dbTx.Exec(ctx, `DELETE FROM feedback_records WHERE id = $1 AND tenant_id = $2`, id, tenantID)
		if err != nil {
			return fmt.Errorf("failed to delete feedback record: %w", err)
		}

		if result.RowsAffected() == 0 {
			return huberrors.NewNotFoundError("feedback record", "feedback record not found")
		}

		return nil
	})
}

// DeleteByIDs deletes the specified feedback records that belong to tenantID and returns the IDs
// actually deleted. One statement runs under the tenant's shared write lock, so it is serialized
// against tenant data purges; IDs that do not exist or belong to another tenant are not touched and
// are not returned. Callers report those as not deleted rather than treating them as an error.
func (r *FeedbackRecordsRepository) DeleteByIDs(
	ctx context.Context, tenantID string, ids []uuid.UUID,
) ([]uuid.UUID, error) {
	// Normalize here too so direct callers take the same advisory lock key as the tenant purge.
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, huberrors.NewValidationError("tenant_id", "tenant_id is required")
	}

	if len(ids) == 0 {
		return []uuid.UUID{}, nil
	}

	deletedIDs := make([]uuid.UUID, 0, len(ids))

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(dbTx tenantWriteTx) error {
		rows, err := dbTx.Query(ctx, `
			DELETE FROM feedback_records
			WHERE tenant_id = $1 AND id = ANY($2::uuid[])
			RETURNING id`, tenantID, ids)
		if err != nil {
			return fmt.Errorf("failed to delete feedback records by ids: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return fmt.Errorf("failed to scan deleted feedback record id: %w", err)
			}

			deletedIDs = append(deletedIDs, id)
		}

		if err := rows.Err(); err != nil {
			return fmt.Errorf("error iterating deleted feedback record ids: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return deletedIDs, nil
}

// DeleteByUser deletes all feedback records matching user_id.
// When tenant_id is provided, deletion is restricted to that tenant; otherwise all user records
// are deleted across tenants (documented GDPR/right-to-erasure exception).
// Every spanned tenant's write lock is acquired before deleting; if any tenant is under purge
// the whole request fails with a retryable conflict. The delete is scoped to the locked tenants,
// so records appearing in new tenants mid-transaction are never touched without a lock.
// Because the tenant set is snapshotted before locking, a record could be written into a new
// (unlocked) tenant for the same user after the snapshot; after deleting, the same transaction
// re-checks for any in-scope record still present and, if found, returns a retryable conflict
// (rolling the whole delete back) rather than reporting an incomplete erasure as success. Erasure
// is idempotent, so the caller's retry converges once writes for the subject have stopped.
// It returns deleted IDs grouped by tenant so callers can publish tenant-scoped side effects.
func (r *FeedbackRecordsRepository) DeleteByUser(
	ctx context.Context, filters *models.DeleteFeedbackRecordsByUserFilters,
) ([]models.DeletedFeedbackRecordsByTenant, error) {
	groups := make([]models.DeletedFeedbackRecordsByTenant, 0)

	err := withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		tenantIDs, err := listUserFeedbackTenants(ctx, dbTx, filters)
		if err != nil {
			return err
		}

		if len(tenantIDs) == 0 {
			// Nothing to delete; keep the endpoint idempotent without taking locks.
			return nil
		}

		if err := tryLockTenantsShared(ctx, dbTx, tenantIDs); err != nil {
			return err
		}

		rows, err := dbTx.Query(ctx, `
			DELETE FROM feedback_records
			WHERE user_id = $1 AND tenant_id = ANY($2)
			RETURNING id, tenant_id`, filters.UserID, tenantIDs)
		if err != nil {
			return fmt.Errorf("failed to delete feedback records by user: %w", err)
		}
		defer rows.Close()

		groupIndexByTenant := make(map[string]int)

		for rows.Next() {
			var (
				id       uuid.UUID
				tenantID string
			)

			if err := rows.Scan(&id, &tenantID); err != nil {
				return fmt.Errorf("failed to scan deleted feedback record id: %w", err)
			}

			groupIndex, ok := groupIndexByTenant[tenantID]
			if !ok {
				groupIndex = len(groups)
				groupIndexByTenant[tenantID] = groupIndex
				groups = append(groups, models.DeletedFeedbackRecordsByTenant{TenantID: tenantID})
			}

			groups[groupIndex].IDs = append(groups[groupIndex].IDs, id)
		}

		if err := rows.Err(); err != nil {
			return fmt.Errorf("error iterating delete feedback records by user result: %w", err)
		}

		// Drift guard: a record for this user may have been written into a tenant
		// not in the locked snapshot (a new tenant for the all-tenant erase, or a
		// concurrent insert into an already-locked tenant). Re-check the in-scope
		// set; if anything survives, fail with a retryable conflict so the whole
		// erase rolls back and the caller retries, rather than reporting a
		// partial erasure as complete.
		if err := ensureNoResidualUserFeedback(ctx, dbTx, filters); err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return groups, nil
}

func (r *FeedbackRecordsRepository) createBatchOnce(
	ctx context.Context, tenantID string, reqs []models.CreateFeedbackRecordRequest, args []any, hook BatchRecordWriteHook,
) ([]BatchCreateOutcome, error) {
	var outcomes []BatchCreateOutcome

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(dbTx tenantWriteTx) error {
		rows, err := dbTx.Query(ctx, batchCreateInsertSQL, args...)
		if err != nil {
			return fmt.Errorf("batch insert feedback records: %w", err)
		}

		created, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*models.FeedbackRecord, error) {
			return scanFeedbackRecord(row)
		})
		if err != nil {
			return fmt.Errorf("batch insert feedback records: %w", err)
		}

		byKey := make(map[batchRecordKey]*models.FeedbackRecord, len(reqs))
		for _, record := range created {
			byKey[batchRecordKey{record.SubmissionID, record.FieldID}] = record
		}

		existing, err := readSkippedBatchRecords(ctx, dbTx, tenantID, reqs, byKey)
		if err != nil {
			return err
		}

		outcomes = make([]BatchCreateOutcome, len(reqs))

		for i := range reqs {
			key := batchRecordKey{reqs[i].SubmissionID, reqs[i].FieldID}
			if record, ok := byKey[key]; ok {
				outcomes[i] = BatchCreateOutcome{Record: record, Created: true}

				continue
			}

			record, ok := existing[key]
			if !ok {
				return errBatchDuplicateVanished
			}

			outcomes[i] = BatchCreateOutcome{Record: record}
		}

		if hook == nil || len(created) == 0 {
			return nil
		}

		tx, ok := dbTx.(pgx.Tx)
		if !ok {
			return errWriteHookNeedsPgxTx
		}

		return hook(ctx, tx, created)
	})
	if err != nil {
		return nil, err
	}

	return outcomes, nil
}

// locateMetadataOverflowSQL returns the zero-based index of the first metadata Postgres cannot
// store as jsonb. pg_input_is_valid (PostgreSQL 16+, Hub's floor) reports the overflow as false
// instead of raising it, so every record is checked in one statement.
const locateMetadataOverflowSQL = `
	SELECT m.ordinality - 1
	FROM unnest($1::text[]) WITH ORDINALITY AS m(doc, ordinality)
	WHERE m.doc IS NOT NULL AND NOT pg_input_is_valid(m.doc, 'jsonb')
	ORDER BY m.ordinality
	LIMIT 1`

// locateMetadataOverflow names the record whose metadata holds a number Postgres numeric cannot
// store, after a batch insert failed on one (22003). The insert reports no row, so the metadata is
// checked record by record in one statement. This runs only on that error path, outside the failed
// transaction. Validation already proved every metadata is otherwise valid JSON; a document that
// fails hard rather than softly (stack depth on extreme nesting) surfaces as the error it is.
func (r *FeedbackRecordsRepository) locateMetadataOverflow(ctx context.Context, reqs []models.CreateFeedbackRecordRequest) error {
	docs := make([]*string, len(reqs))
	for i := range reqs {
		docs[i] = metadataText(reqs[i].Metadata)
	}

	var index int

	err := r.db.QueryRow(ctx, locateMetadataOverflowSQL, docs).Scan(&index)

	switch {
	case err == nil:
		return huberrors.NewValidationError(fmt.Sprintf("records[%d].metadata", index), numericOverflowMessage)
	case errors.Is(err, pgx.ErrNoRows):
		return huberrors.NewValidationError("records", "a metadata value "+numericOverflowMessage)
	default:
		// A cancelled request or a lost connection is not the caller's fault; do not answer 400.
		return fmt.Errorf("locate metadata overflow: %w", err)
	}
}

// ensureNoResidualUserFeedback returns a retryable tenant write conflict if any
// in-scope feedback record for the user still exists after DeleteByUser's delete.
func ensureNoResidualUserFeedback(
	ctx context.Context, dbTx tenantWriteTx, filters *models.DeleteFeedbackRecordsByUserFilters,
) error {
	query := `SELECT EXISTS (SELECT 1 FROM feedback_records WHERE user_id = $1`
	args := []any{filters.UserID}

	if filters.TenantID != nil {
		query += ` AND tenant_id = $2`

		args = append(args, *filters.TenantID)
	}

	query += `)`

	var remaining bool
	if err := dbTx.QueryRow(ctx, query, args...).Scan(&remaining); err != nil {
		return fmt.Errorf("check residual feedback records for user: %w", err)
	}

	if remaining {
		return huberrors.NewTenantWriteConflictError("feedback records for this user changed during deletion; retry")
	}

	return nil
}

// listUserFeedbackTenants returns the distinct tenant boundaries holding feedback
// records for the user (optionally restricted to one tenant), so DeleteByUser can
// lock each one before deleting.
func listUserFeedbackTenants(
	ctx context.Context, dbTx tenantWriteTx, filters *models.DeleteFeedbackRecordsByUserFilters,
) ([]string, error) {
	query := `SELECT DISTINCT tenant_id FROM feedback_records WHERE user_id = $1`
	args := []any{filters.UserID}

	if filters.TenantID != nil {
		query += ` AND tenant_id = $2`

		args = append(args, *filters.TenantID)
	}

	query += ` ORDER BY tenant_id`

	rows, err := dbTx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list tenants for user feedback records: %w", err)
	}
	defer rows.Close()

	var tenantIDs []string

	for rows.Next() {
		var tenantID string
		if err := rows.Scan(&tenantID); err != nil {
			return nil, fmt.Errorf("failed to scan tenant id: %w", err)
		}

		tenantIDs = append(tenantIDs, tenantID)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating tenants for user feedback records: %w", err)
	}

	return tenantIDs, nil
}

// fetchFeedbackRecords executes the given query and scans rows into FeedbackRecord slices.
// Used by List and ListAfterCursor to avoid duplicating SELECT/scan logic.
func (r *FeedbackRecordsRepository) fetchFeedbackRecords(
	ctx context.Context, query string, args ...any,
) ([]models.FeedbackRecord, error) {
	rows, err := r.db.Query(ctx, query, filterQueryArgs(args)...)
	if err != nil {
		return nil, fmt.Errorf("failed to list feedback records: %w", err)
	}
	defer rows.Close()

	records := []models.FeedbackRecord{}

	for rows.Next() {
		record, err := scanFeedbackRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan feedback record: %w", err)
		}

		records = append(records, *record)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating feedback records: %w", err)
	}

	return records, nil
}

// writeEmotions is the shared write path for SetEmotions/ClearEmotions. classified controls the
// completion marker: NOW() for a classifier result, NULL when clearing.
func (r *FeedbackRecordsRepository) writeEmotions(
	ctx context.Context, feedbackRecordID uuid.UUID, emotionsArg any, classified bool,
	stillCurrent func(valueText *string) bool,
) error {
	return withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		// Emotions ride the feedback record's tenant boundary; resolve and lock it so the write
		// cannot race a tenant data purge.
		if _, err := lockFeedbackRecordTenantShared(ctx, dbTx, feedbackRecordID); err != nil {
			return err
		}

		if err := guardValueTextCurrent(ctx, dbTx, feedbackRecordID, stillCurrent,
			huberrors.ErrClassificationSuperseded); err != nil {
			return err
		}

		// The marker is stamped from the DB clock, like updated_at beside it, rather than the pod's
		// clock -- every other timestamp on this table is server-generated, and the two should not
		// be able to disagree. CASE keeps it NULL when clearing.
		tag, err := dbTx.Exec(ctx, `
			UPDATE feedback_records
			SET emotions = $2,
				emotions_classified_at = CASE WHEN $3::boolean THEN NOW() END,
				updated_at = NOW()
			WHERE id = $1`,
			feedbackRecordID, emotionsArg, classified,
		)
		if err != nil {
			return fmt.Errorf("set feedback record emotions: %w", err)
		}

		// Locked above, so zero rows means the record was deleted between the lock and this write:
		// surface NotFound so the worker treats it as a benign skip.
		if tag.RowsAffected() == 0 {
			return huberrors.NewNotFoundError("feedback record", "feedback record not found")
		}

		return clearEnrichmentFailure(ctx, dbTx, feedbackRecordID, models.EnrichmentNameEmotions)
	})
}

// clearEnrichmentFailure removes the failure marker for one (record, enrichment) as part of the
// successful write that resolved it.
//
// The markers were designed as advisory — write-free on success, on the reasoning that "a stale
// row stops counting the moment the record is done". That has a hole: done is not permanent.
// Editing value_text nulls the translation columns, and changing a tenant's target_language shifts
// the effective target so an already-translated record stops matching it. Either revives a marker
// from a failure resolved long ago, and the endpoint then reports `failed` for work that is merely
// re-queued — the wrong-progress symptom the whole feature exists to remove.
//
// So success cleans up after itself. One indexed delete against the primary key, inside a
// transaction the write already opens, and a no-op probe when there is no marker — the
// overwhelmingly common case, since most records never fail.
//
// A timestamp comparison was tried first and is the wrong shape: updated_at is RECORD-level while
// markers are per (record, enrichment), so a successful sentiment write would invalidate the
// emotions and translation markers too. On a real run that silently dropped 7% of records out of
// the accounted set.
//
// This does NOT run on the failure paths, which upsert: the newest outcome for a (record,
// enrichment) is the one worth keeping.
func clearEnrichmentFailure(
	ctx context.Context, dbTx tenantWriteTx, feedbackRecordID uuid.UUID, enrichment string,
) error {
	if _, err := dbTx.Exec(ctx, `
		DELETE FROM feedback_record_enrichment_failures
		WHERE feedback_record_id = $1 AND enrichment = $2`,
		feedbackRecordID, enrichment,
	); err != nil {
		return fmt.Errorf("clear enrichment failure marker: %w", err)
	}

	return nil
}
