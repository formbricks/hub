package repository

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

var errEmbeddingBackfillTenantRequired = errors.New("tenant id is required for tenant embedding backfill")

const (
	// trimSpaceCharactersSQL is the complete Unicode White_Space set used by Go strings.TrimSpace.
	// Unicode escape literals keep the characters visible and make the result stable across supported
	// PostgreSQL versions (PostgreSQL 16 interprets E'\v' as the literal letter "v").
	trimSpaceCharactersSQL = `U&'\0009\000A\000B\000C\000D\0020' ||
		U&'\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A' ||
		U&'\2028\2029\202F\205F\3000'`
	// Translations aid clustering only when the record has an eligible original answer.
	taxonomyEmbeddingInputTextSQL = `CASE WHEN ` + taxonomyEligibleOriginalTextSQL + ` IS NOT NULL THEN COALESCE(
		NULLIF(btrim(` + taxonomyOriginalTranslationSQL + `, ` + trimSpaceCharactersSQL + `), ''),
		` + taxonomyEligibleOriginalTextSQL + `
	) END`
	// All readiness, snapshots, backfills, repair and gauges share the original-answer rule.
	taxonomyEmbeddingEligibleTextSQL = taxonomyEligibleOriginalTextSQL + ` IS NOT NULL`
	// rawEmbeddingEligibleTextSQL is the raw (search) embedding's eligibility rule, the SQL twin of
	// the live provider's non-empty BuildEmbeddingInput check: non-blank value_text, any field type.
	rawEmbeddingEligibleTextSQL = `NULLIF(btrim(fr.value_text, ` + trimSpaceCharactersSQL + `), '') IS NOT NULL`

	// hnswEfSearch increases HNSW graph traversal candidates (default 40); higher improves recall.
	hnswEfSearch = 200
	// hnswIterativeScanMode makes the HNSW scan resume past ef_search candidates until the query's
	// LIMIT is satisfied (pgvector >= 0.8). Without it, the index emits at most ef_search rows
	// BEFORE the model/tenant post-filters, so a tenant sharing an index with larger tenants gets
	// short or empty pages and pagination silently caps at ~ef_search total results. strict_order
	// preserves exact distance ordering, which the keyset cursor relies on.
	hnswIterativeScanMode = "strict_order"
	// nearestOverFetchFactor: request this many times the requested limit, then filter by minScore in Go,
	// so that after tenant/minScore filtering we still have enough results (avoids iterative scan being blocked by WHERE score threshold).
	nearestOverFetchFactor = 3
	// maxNearestFetchLimit caps over-fetched rows per query to avoid excessive memory/scan.
	maxNearestFetchLimit = 2000
)

var (
	// ErrEmbeddingDimensionMismatch is returned when an embedding slice length does not match EmbeddingVectorDimensions.
	ErrEmbeddingDimensionMismatch = errors.New("embedding dimension mismatch")

	errNoCurrentEmbeddingModels = errors.New("at least one current embedding model is required")
)

// EmbeddingsRepository handles data access for the embeddings table.
type EmbeddingsRepository struct {
	db *pgxpool.Pool
	// iterativeScanUnavailable latches when the server rejects hnsw.iterative_scan (pgvector
	// < 0.8), so searches fall back to the plain ef_search-bounded scan instead of failing.
	iterativeScanUnavailable atomic.Bool
	iterativeScanWarn        sync.Once
}

// NewEmbeddingsRepository creates a new embeddings repository.
func NewEmbeddingsRepository(db *pgxpool.Pool) *EmbeddingsRepository {
	return &EmbeddingsRepository{db: db}
}

// IterativeScanDegraded reports whether HNSW iterative_scan has been latched off after the server
// rejected it (pgvector < 0.8). While true, nearest-neighbor recall is capped at ef_search until
// the process restarts. Surfaced as a gauge so the silent degradation is alertable, not just a
// one-time log line.
func (r *EmbeddingsRepository) IterativeScanDegraded() bool {
	return r.iterativeScanUnavailable.Load()
}

// rollbackQuietly rolls back tx, logging (rather than returning) an unexpected rollback error.
func rollbackQuietly(ctx context.Context, tx pgx.Tx, msg string) {
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		slog.Error(msg, "error", err)
	}
}

// embeddingEligibleTextSQL returns the eligibility rule for an input kind: the records whose
// embedding input is non-empty, so the live provider embeds them.
func embeddingEligibleTextSQL(kind models.EmbeddingInputKind) string {
	if kind.ReadsTranslation() {
		return taxonomyEmbeddingEligibleTextSQL
	}

	return rawEmbeddingEligibleTextSQL
}

// embeddingSourceHashSQL returns the expression (over feedback_records aliased fr) that
// fingerprints the columns an input kind's embedding input is built from: field_label and
// value_text for the raw kind, plus translation and eligible original content for taxonomy. The upsert stores
// it for the row it has just locked and checked; the repair sweep recomputes it to find vectors
// whose record has since changed. One definition serves both, so they cannot drift.
//
// Each column is length-prefixed (-1 for NULL) so no value can shift a boundary into its neighbour
// and NULL stays distinct from an empty string. A difference that does not change the built input
// (say, trailing whitespace) costs one redundant re-embed, never a missed one. The model's document
// prefix and EMBEDDING_MAX_INPUT_BYTES are deployment settings, not record content, and are not
// covered: changing either does not mark existing vectors stale.
func embeddingSourceHashSQL(kind models.EmbeddingInputKind) string {
	columns := []string{"fr.field_label", "fr.value_text", "fr.value_text_translated", "(" + taxonomyOriginalAnswerTextSQL + ")"}
	if !kind.ReadsTranslation() {
		return lengthPrefixedEmbeddingHashSQL(columns[:2])
	}

	legacyHash := lengthPrefixedEmbeddingHashSQL(columns[:3])
	selectedOriginalHash := lengthPrefixedEmbeddingHashSQL(columns)

	// Ordinary originals retain the predecessor hash: deploying new provenance must not enqueue
	// every unchanged vector. A newly selected write-in differs from the old value_text input.
	return "CASE WHEN (" + taxonomyOriginalAnswerTextSQL + `) COLLATE "C" IS NOT DISTINCT FROM fr.value_text COLLATE "C" THEN ` +
		legacyHash + " ELSE " + selectedOriginalHash + " END"
}

func lengthPrefixedEmbeddingHashSQL(columns []string) string {
	const partsPerColumn = 2 // length prefix, value

	parts := make([]string, 0, partsPerColumn*len(columns))
	for _, column := range columns {
		parts = append(parts, "coalesce(octet_length("+column+"), -1)", column)
	}

	return "sha256(convert_to(concat_ws(chr(31), " + strings.Join(parts, ", ") + "), 'UTF8'))"
}

// Upsert inserts or updates the embedding for (feedback_record_id, model). On conflict updates
// embedding, updated_at and source_hash. Uses halfvec storage (2 bytes per dimension); pgvector-go
// converts float32 to float16 when encoding. embedding must have length
// models.EmbeddingVectorDimensions (fixed 768). inputKind selects which columns source_hash covers.
//
// stillCurrent (optional) guards against the concurrent-jobs race: two jobs for the same record
// run in parallel and the one that read OLDER content lands its write LAST, attaching a stale
// vector the repair sweep would then have to find and redo. Under a per-record
// advisory lock the record's current content is re-read and compared; a mismatch returns
// huberrors.ErrEmbeddingSuperseded — a benign skip, since the job holding the current content
// writes the row.
func (r *EmbeddingsRepository) Upsert(
	ctx context.Context, feedbackRecordID uuid.UUID, model string, inputKind models.EmbeddingInputKind,
	embedding []float32, stillCurrent func(record *models.FeedbackRecord) bool,
) error {
	if len(embedding) != models.EmbeddingVectorDimensions {
		return fmt.Errorf("%w: got %d, want %d", ErrEmbeddingDimensionMismatch, len(embedding), models.EmbeddingVectorDimensions)
	}

	vec := pgvector.NewHalfVector(embedding)
	now := time.Now()

	return withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		// Embeddings derive their tenant boundary from the parent feedback
		// record; resolve and lock it so embedding writes cannot race a tenant
		// data purge. A missing parent means the record was deleted or purged.
		if _, err := lockFeedbackRecordTenantShared(ctx, dbTx, feedbackRecordID); err != nil {
			return err
		}

		if err := guardEmbeddingSourceCurrent(ctx, dbTx, feedbackRecordID, stillCurrent); err != nil {
			return err
		}

		// source_hash is computed from the row locked and checked above, so it describes exactly
		// the content this vector was built from (see embeddingSourceHashSQL).
		_, err := dbTx.Exec(ctx, `
			INSERT INTO embeddings (feedback_record_id, embedding, model, created_at, updated_at, source_hash)
			SELECT $1, $2, $3, $4, $5, `+embeddingSourceHashSQL(inputKind)+`
			FROM feedback_records fr
			WHERE fr.id = $1
			ON CONFLICT (feedback_record_id, model)
			DO UPDATE SET embedding = EXCLUDED.embedding, updated_at = $5, source_hash = EXCLUDED.source_hash`,
			feedbackRecordID, vec, model, now, now,
		)
		if err != nil {
			return fmt.Errorf("embeddings upsert: %w", err)
		}

		return nil
	})
}

// DeleteByFeedbackRecordAndModel removes the embedding row for the given feedback record and model.
// stillCurrent (optional) has the same stale-write guard semantics as Upsert: a clear enqueued for
// since-changed content must not delete the vector a newer job wrote.
func (r *EmbeddingsRepository) DeleteByFeedbackRecordAndModel(
	ctx context.Context, feedbackRecordID uuid.UUID, model string,
	stillCurrent func(record *models.FeedbackRecord) bool,
) error {
	return withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		if _, err := lockFeedbackRecordTenantShared(ctx, dbTx, feedbackRecordID); err != nil {
			return err
		}

		if err := guardEmbeddingSourceCurrent(ctx, dbTx, feedbackRecordID, stillCurrent); err != nil {
			return err
		}

		_, err := dbTx.Exec(ctx,
			`DELETE FROM embeddings WHERE feedback_record_id = $1 AND model = $2`,
			feedbackRecordID, model,
		)
		if err != nil {
			return fmt.Errorf("embeddings delete: %w", err)
		}

		return nil
	})
}

// guardEmbeddingSourceCurrent serializes same-record embedding writes (per-record advisory
// transaction lock — a hash collision merely over-serializes) and re-reads the record's current
// content for the stillCurrent check. Returns ErrEmbeddingSuperseded when the content moved on,
// NotFound when the record vanished mid-transaction, and nil (no-op) when stillCurrent is nil.
func guardEmbeddingSourceCurrent(
	ctx context.Context, dbTx tenantWriteTx, feedbackRecordID uuid.UUID,
	stillCurrent func(record *models.FeedbackRecord) bool,
) error {
	if stillCurrent == nil {
		return nil
	}

	if _, err := dbTx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, feedbackRecordID,
	); err != nil {
		return fmt.Errorf("lock feedback record for embedding write: %w", err)
	}

	var record models.FeedbackRecord

	// FOR UPDATE row-locks the record until this write commits, so a concurrent PATCH Update
	// (which does not take the per-record advisory lock) cannot change the content between this
	// re-read and the embedding write — closing the check-then-write window like the classify
	// sibling guardValueTextCurrent. Crucial here: embeddings have no eager-clear or NULL-rows
	// backfill, so a stale vector that lands last is otherwise permanent.
	err := dbTx.QueryRow(ctx,
		`SELECT field_label, value_text, value_text_translated, source_type, field_type, metadata, tenant_id
		 FROM feedback_records WHERE id = $1 FOR UPDATE`, feedbackRecordID,
	).Scan(&record.FieldLabel, &record.ValueText, &record.ValueTextTranslated,
		&record.SourceType, &record.FieldType, &record.Metadata, &record.TenantID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return huberrors.NewNotFoundError("feedback record", "feedback record not found")
		}

		return fmt.Errorf("read feedback record content for embedding write: %w", err)
	}

	if !stillCurrent(&record) {
		return huberrors.ErrEmbeddingSuperseded
	}

	return nil
}

// DeleteEmbeddingsForOtherModels batch-deletes embedding rows whose model is not in the
// current model set. Reads only ever join on active models, so such rows are dead weight.
// Batched (batchSize rows per DELETE) so a large prune never holds long row locks or
// produces one giant WAL burst. Returns the total deleted. Run only after a model
// migration's backfill has completed, or reads using that model go dark until the new
// model's vectors exist.
func (r *EmbeddingsRepository) DeleteEmbeddingsForOtherModels(
	ctx context.Context, currentModel string, batchSize int, additionalCurrentModels ...string,
) (int64, error) {
	currentModels := normalizeEmbeddingModels(append([]string{currentModel}, additionalCurrentModels...))
	if len(currentModels) == 0 {
		return 0, errNoCurrentEmbeddingModels
	}

	var total int64

	for {
		tag, err := r.db.Exec(ctx, `
			DELETE FROM embeddings WHERE id IN (
				SELECT id FROM embeddings WHERE NOT (model = ANY($1::text[])) LIMIT $2
			)`, currentModels, batchSize)
		if err != nil {
			return total, fmt.Errorf("delete stale-model embeddings: %w", err)
		}

		deleted := tag.RowsAffected()
		total += deleted

		if deleted < int64(batchSize) {
			return total, nil
		}
	}
}

func normalizeEmbeddingModels(models []string) []string {
	seen := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))

	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}

		if _, ok := seen[model]; ok {
			continue
		}

		seen[model] = struct{}{}
		out = append(out, model)
	}

	return out
}

// PendingEmbeddingsFilter selects the records whose embedding for Model is owed repair. The
// repair sweep and the operator backfill both select through it, so they cannot drift apart. The
// tenant scope is not part of it: callers pick a deployment-wide or a tenant entry point.
type PendingEmbeddingsFilter struct {
	Model     string
	InputKind models.EmbeddingInputKind
	// RetryBefore: a record whose last attempt failed transiently after this is cooling down.
	RetryBefore time.Time
	// IncludeLegacy also selects vectors written before source_hash existed, so an operator can
	// re-verify one tenant's older vectors. The sweep never does: legacy vectors are trusted.
	IncludeLegacy bool
	// IncludeTerminal also selects records whose current revision the provider rejected outright,
	// for an operator who has changed what made it reject them (a lower input cap, a relaxed
	// policy). The sweep never does: it would spend a call on every pass forever.
	IncludeTerminal bool
	// AfterID continues a single pass in id order after this record; uuid.Nil starts at the
	// beginning. Ids are server-assigned UUIDv7s, so unlike collected_at (client-supplied, and
	// unbounded in the database) they always make a usable cursor.
	AfterID uuid.UUID
}

// pendingEmbeddingsQuery builds the pending-set query for filter, restricted to tenantID when it is
// non-nil, with columns as its select list and orderBy/limit appended. With orderBy "" it appends
// no ORDER BY or LIMIT, for a count or for a caller that bounds the result itself.
// It selects records whose vector for the model is:
//
//   - missing: eligible for the input kind (embeddingEligibleTextSQL) and no vector;
//   - stale: a vector whose source_hash no longer matches the record's content
//     (embeddingSourceHashSQL). A NULL hash predates hashing and is trusted as current unless the
//     filter includes legacy vectors;
//   - orphaned: a vector although the record no longer has any text. The worker clears it;
//
// and that have no embedding job in flight on any queue. Terminal failures for the current model
// and revision are excluded (unless the filter includes them): retrying content the provider has
// conclusively rejected would spend a call on every pass forever. Non-terminal failures become
// eligible after RetryBefore, so the same poison records cannot monopolize every bounded sweep.
// Every fragment is a compile-time constant; values travel as parameters ($1 model, $2 input kind,
// $3 failure-marker enrichment, $4 retry-before, $5 include legacy, $6 include terminal, then the
// tenant, the cursor and the limit as present).
func pendingEmbeddingsQuery(
	filter PendingEmbeddingsFilter, tenantID *string, columns, orderBy string, limit int,
) (string, []any) {
	kind := models.NormalizeEmbeddingInputKind(filter.InputKind)
	eligible := embeddingEligibleTextSQL(kind)
	args := []any{
		filter.Model, kind, kind.EnrichmentName(), filter.RetryBefore,
		filter.IncludeLegacy, filter.IncludeTerminal,
	}

	// Scope predicates are emitted only when they restrict anything: a constant-true parameter
	// predicate still costs a selectivity guess once pgx's statement cache makes Postgres plan the
	// query generically.
	scope := "TRUE"

	if tenantID != nil {
		args = append(args, *tenantID)
		scope += fmt.Sprintf(" AND fr.tenant_id = $%d", len(args))
	}

	if filter.AfterID != uuid.Nil {
		args = append(args, filter.AfterID)
		scope += fmt.Sprintf(" AND fr.id > $%d", len(args))
	}

	tail := ""

	if orderBy != "" {
		args = append(args, limit)
		tail = fmt.Sprintf("\n\t\tORDER BY %s\n\t\tLIMIT $%d", orderBy, len(args))
	}

	return `
		SELECT ` + columns + `
		FROM feedback_records fr
		LEFT JOIN embeddings e
		  ON e.feedback_record_id = fr.id AND e.model = $1
		LEFT JOIN feedback_record_enrichment_failures failure
		  ON failure.feedback_record_id = fr.id
		 AND failure.enrichment = $3
		 AND failure.context_key = $1
		 AND failure.source_updated_at = fr.updated_at
		WHERE ` + scope + `
		  AND (
			(` + eligible + ` AND (
			  e.feedback_record_id IS NULL
			  OR (e.source_hash IS NOT NULL AND e.source_hash <> ` + embeddingSourceHashSQL(kind) + `)
			  OR ($5 AND e.source_hash IS NULL)
			))
			OR (e.feedback_record_id IS NOT NULL AND NOT (` + eligible + `))
		  )
		  AND (failure.feedback_record_id IS NULL OR $6 OR (
		    NOT failure.terminal AND failure.failed_at <= $4
		  ))
		  AND NOT EXISTS (
			SELECT 1
			FROM river_job job
			WHERE job.kind = 'feedback_embedding'
			  AND job.state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
			  -- River's GIN index on args supports containment; separate ->> equality
			  -- predicates would filter every job remaining after the kind lookup.
			  AND job.args @> jsonb_build_object(
				'feedback_record_id', fr.id::text,
				'model', $1::text,
				'input_kind', $2::text
			  )
		  )` + tail, args
}

// ListPendingEmbeddingTargets returns up to limit records owed repair for model, deployment-wide,
// for the repair sweep. Tenants take turns (see tenantFairPendingEmbeddingsQuery): every tenant with
// work owed gets its oldest record before any tenant gets its second, so one tenant's backlog, or a
// set of its records that keep failing transiently and return after every cooldown, takes only its
// share of each sweep rather than all of it.
//
// The ordered eligibility scan is deliberately deployment-wide rather than tenant-scoped: the
// repair lane must make progress without requiring tenant discovery. Its operational impact is
// bounded by the five-minute sweep cadence and two-minute worker deadline, while the LIMIT bounds
// returned rows and queued work (not scan cost). Hashing every embedded record's content is part
// of that scan (see tenantFairPendingEmbeddingsQuery for its measured cost). A cheaper prefilter
// on updated_at is not safe: an edit whose transaction started before a vector's write but
// committed after it carries the older timestamp. Changing the access path requires
// production-scale query-plan evidence.
func (r *EmbeddingsRepository) ListPendingEmbeddingTargets(
	ctx context.Context, model string, inputKind models.EmbeddingInputKind, retryBefore time.Time, limit int,
) ([]models.EmbeddingTarget, error) {
	if limit <= 0 {
		return []models.EmbeddingTarget{}, nil
	}

	query, args := tenantFairPendingEmbeddingsQuery(PendingEmbeddingsFilter{
		Model: model, InputKind: inputKind, RetryBefore: retryBefore,
	}, limit)

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list pending embedding targets: %w", err)
	}

	targets, err := pgx.CollectRows(rows, pgx.RowToStructByPos[models.EmbeddingTarget])
	if err != nil {
		return nil, fmt.Errorf("scan pending embedding targets: %w", err)
	}

	return targets, nil
}

// tenantFairPendingEmbeddingsQuery selects up to limit records of the deployment-wide pending set
// round-robin across tenants: rank each tenant's records by id, then take rank 1 of every tenant,
// then rank 2, and so on. Ids are server-assigned UUIDv7s, so within a tenant, and between tenants
// in one round, older writes come first (to the millisecond before PostgreSQL 18, whose bootstrap
// uuidv7() fills the rest at random). collected_at is not used: it is client-supplied and
// unbounded, so a tenant importing old history would otherwise sort ahead of everyone.
//
// The ranking sorts the whole pending set, so unlike a plain ORDER BY ... LIMIT it cannot stop at
// the first rows of an index while a backlog is owed. The scan reads every candidate when nothing is
// owed anyway (see ListPendingEmbeddingTargets), so this costs the backlog case what the steady
// state already costs. Measured on PostgreSQL 18, 200k records over 100 tenants, raw model, limit
// 100, against the collected_at ordering it replaced: nothing owed ~120 ms (was ~450 ms), 1% owed
// ~105 ms (was ~20 ms), everything owed ~215 ms (was under 1 ms). At 1M records over 500 tenants
// with everything owed (a new model's rollout) it takes ~1.4 s, sorting on disk under the default
// 4 MB work_mem: within the worker deadline and below the nothing-owed cost of the old query at
// that size. tenant_rank <= limit lets Postgres skip numbering the rest of a tenant's records (the
// sort still covers the whole set).
//
// Rounds are ordered by each tenant's oldest pending id and nothing rotates between sweeps, so when
// more tenants owe work than the sweep has room for, each sweep serves the tenants with the oldest
// work. Every tenant still gets at most one slot per round, so none can crowd out the rest.
func tenantFairPendingEmbeddingsQuery(filter PendingEmbeddingsFilter, limit int) (string, []any) {
	filter.AfterID = uuid.Nil
	inner, args := pendingEmbeddingsQuery(filter, nil,
		"fr.id, fr.tenant_id, row_number() OVER (PARTITION BY fr.tenant_id ORDER BY fr.id) AS tenant_rank",
		"", 0)
	args = append(args, limit)
	limitParam := len(args)

	return fmt.Sprintf(`
		SELECT pending.id, pending.tenant_id
		FROM (%s
		) pending
		WHERE pending.tenant_rank <= $%d
		ORDER BY pending.tenant_rank, pending.id
		LIMIT $%d`, inner, limitParam, limitParam), args
}

// ListPendingEmbeddings returns up to limit records owed repair under filter across the
// deployment, in id order, so the operator backfill can page through the whole set in one pass by
// passing the last id back as AfterID.
func (r *EmbeddingsRepository) ListPendingEmbeddings(
	ctx context.Context, filter PendingEmbeddingsFilter, limit int,
) ([]models.EmbeddingTarget, error) {
	return r.listPendingEmbeddingTargets(ctx, filter, nil, "fr.id", limit)
}

// ListTenantPendingEmbeddings is ListPendingEmbeddings for one tenant (a feedback directory).
func (r *EmbeddingsRepository) ListTenantPendingEmbeddings(
	ctx context.Context, tenantID string, filter PendingEmbeddingsFilter, limit int,
) ([]models.EmbeddingTarget, error) {
	if tenantID == "" {
		return nil, errEmbeddingBackfillTenantRequired
	}

	return r.listPendingEmbeddingTargets(ctx, filter, &tenantID, "fr.id", limit)
}

// CountPendingEmbeddings counts the records owed repair under filter across the deployment.
func (r *EmbeddingsRepository) CountPendingEmbeddings(ctx context.Context, filter PendingEmbeddingsFilter) (int, error) {
	return r.countPendingEmbeddings(ctx, filter, nil)
}

// CountTenantPendingEmbeddings counts one tenant's records owed repair under filter.
func (r *EmbeddingsRepository) CountTenantPendingEmbeddings(
	ctx context.Context, tenantID string, filter PendingEmbeddingsFilter,
) (int, error) {
	if tenantID == "" {
		return 0, errEmbeddingBackfillTenantRequired
	}

	return r.countPendingEmbeddings(ctx, filter, &tenantID)
}

// EmbeddingIsCurrent reports whether the record already has a vector for model built from its
// current content. The worker asks before calling the provider, so a repair or backfill job that
// lands after a live job (or a re-run after a crash) costs one indexed lookup, not a provider call.
// A legacy vector (no source_hash) is never current here: re-embedding it is what records the hash.
func (r *EmbeddingsRepository) EmbeddingIsCurrent(
	ctx context.Context, feedbackRecordID uuid.UUID, model string, inputKind models.EmbeddingInputKind,
) (bool, error) {
	var current bool
	if err := r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM embeddings e
			JOIN feedback_records fr ON fr.id = e.feedback_record_id
			WHERE e.feedback_record_id = $1 AND e.model = $2
			  AND e.source_hash = `+embeddingSourceHashSQL(inputKind)+`
		)`, feedbackRecordID, model,
	).Scan(&current); err != nil {
		return false, fmt.Errorf("check embedding is current: %w", err)
	}

	return current, nil
}

// CountCurrentEmbeddingTargets counts targets whose tenant and record have a vector for the
// model built from the current content. Legacy vectors without a source hash do not count.
func (r *EmbeddingsRepository) CountCurrentEmbeddingTargets(
	ctx context.Context, targets []models.EmbeddingTarget, model string, inputKind models.EmbeddingInputKind,
) (int, error) {
	ids := make([]uuid.UUID, len(targets))
	tenantIDs := make([]string, len(targets))

	for index, target := range targets {
		ids[index] = target.FeedbackRecordID
		tenantIDs[index] = target.TenantID
	}

	var count int
	if err := r.db.QueryRow(ctx, `
		SELECT count(*)
		FROM unnest($1::uuid[], $2::text[]) AS target(record_id, tenant_id)
		JOIN feedback_records fr ON fr.id = target.record_id AND fr.tenant_id = target.tenant_id
		JOIN embeddings e ON e.feedback_record_id = fr.id AND e.model = $3
		WHERE e.source_hash = `+embeddingSourceHashSQL(inputKind), ids, tenantIDs, model,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count current embedding targets: %w", err)
	}

	return count, nil
}

//nolint:funcorder // scoped helpers stay with the public pending-set methods
func (r *EmbeddingsRepository) listPendingEmbeddingTargets(
	ctx context.Context, filter PendingEmbeddingsFilter, tenantID *string, orderBy string, limit int,
) ([]models.EmbeddingTarget, error) {
	if limit <= 0 {
		return []models.EmbeddingTarget{}, nil
	}

	query, args := pendingEmbeddingsQuery(filter, tenantID, "fr.id, fr.tenant_id", orderBy, limit)

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list pending embeddings: %w", err)
	}

	ids, err := pgx.CollectRows(rows, pgx.RowToStructByPos[models.EmbeddingTarget])
	if err != nil {
		return nil, fmt.Errorf("scan pending embeddings: %w", err)
	}

	return ids, nil
}

//nolint:funcorder // scoped helpers stay with the public pending-set methods
func (r *EmbeddingsRepository) countPendingEmbeddings(
	ctx context.Context, filter PendingEmbeddingsFilter, tenantID *string,
) (int, error) {
	filter.AfterID = uuid.Nil
	query, args := pendingEmbeddingsQuery(filter, tenantID, "COUNT(*)::int", "", 0)

	var count int
	if err := r.db.QueryRow(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count pending embeddings: %w", err)
	}

	return count, nil
}

// CountRunnableEmbeddingJobs returns the current runnable depth of one embedding queue. Retryable
// jobs are included: although they are waiting out backoff rather than occupying a worker now,
// excluding them would let every sweep add another copy and defeat the target-depth bound.
func (r *EmbeddingsRepository) CountRunnableEmbeddingJobs(ctx context.Context, queue string) (int, error) {
	var count int
	if err := r.db.QueryRow(ctx, `
		SELECT COUNT(*)::int
		FROM river_job
		WHERE queue = $1
		  AND kind = 'feedback_embedding'
		  AND state IN ('available', 'pending', 'retryable', 'running', 'scheduled')`, queue,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count runnable embedding jobs: %w", err)
	}

	return count, nil
}

// TenantExistsForEmbeddingBackfill reports whether Hub knows the tenant through feedback records
// or tenant settings. Hub has no authoritative tenants table, so checking both data sources lets the
// operator distinguish a likely typo from an existing tenant with nothing left to repair.
func (r *EmbeddingsRepository) TenantExistsForEmbeddingBackfill(ctx context.Context, tenantID string) (bool, error) {
	if tenantID == "" {
		return false, errEmbeddingBackfillTenantRequired
	}

	const query = `
		SELECT EXISTS (
			SELECT 1 FROM feedback_records WHERE tenant_id = $1
			UNION ALL
			SELECT 1 FROM tenant_settings WHERE tenant_id = $1
		)`

	var exists bool
	if err := r.db.QueryRow(ctx, query, tenantID).Scan(&exists); err != nil {
		return false, fmt.Errorf("check tenant for embedding backfill: %w", err)
	}

	return exists, nil
}

// ErrEmbeddingNotFound is returned when no embedding row exists for the given feedback record and model.
var ErrEmbeddingNotFound = errors.New("embedding not found for feedback record and model")

// GetEmbeddingByFeedbackRecordAndModel returns the stored embedding for the given feedback record and model.
// Returns ErrEmbeddingNotFound when no row exists (record not embedded yet).
func (r *EmbeddingsRepository) GetEmbeddingByFeedbackRecordAndModel(
	ctx context.Context, feedbackRecordID uuid.UUID, model string,
) ([]float32, error) {
	embedding, _, err := r.GetEmbeddingAndTenantByFeedbackRecordAndModel(ctx, feedbackRecordID, model)
	if err != nil {
		return nil, err
	}

	return embedding, nil
}

// GetEmbeddingAndTenantByFeedbackRecordAndModel returns the stored embedding and its feedback record tenant.
// Used by record-level similar feedback so the source record determines the tenant boundary for the search.
// Returns ErrEmbeddingNotFound when no embedding exists for the current model.
func (r *EmbeddingsRepository) GetEmbeddingAndTenantByFeedbackRecordAndModel(
	ctx context.Context, feedbackRecordID uuid.UUID, model string,
) ([]float32, string, error) {
	var (
		vec      pgvector.HalfVector
		tenantID string
	)

	err := r.db.QueryRow(ctx,
		`SELECT e.embedding, fr.tenant_id FROM embeddings e
		 INNER JOIN feedback_records fr ON fr.id = e.feedback_record_id
		 WHERE e.feedback_record_id = $1 AND e.model = $2`,
		feedbackRecordID, model,
	).Scan(&vec, &tenantID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrEmbeddingNotFound
		}

		return nil, "", fmt.Errorf("get embedding and tenant: %w", err)
	}

	return vec.Slice(), tenantID, nil
}

// NearestFeedbackRecordsByEmbedding returns feedback record IDs and similarity scores (0..1) for the
// nearest neighbors to queryEmbedding, filtered by model and tenant. Rows with score < minScore are
// filtered in application code (not in WHERE) so pgvector's iterative index scan can run. The query
// vector is sent full-precision and implicitly cast to halfvec by the <=> operator (that cast is
// what makes the halfvec index usable). Sets hnsw.ef_search and iterative scan for recall.
// Over-fetches then trims to limit to account for tenant/minScore filtering. excludeID optionally
// excludes one feedback record (e.g. for "similar" endpoint). First page only; use
// NearestFeedbackRecordsByEmbeddingAfterCursor for next pages.
func (r *EmbeddingsRepository) NearestFeedbackRecordsByEmbedding(
	ctx context.Context, model string, queryEmbedding []float32, tenantID string, limit int, excludeID *uuid.UUID, minScore float64,
) ([]models.FeedbackRecordWithScore, bool, error) {
	if len(queryEmbedding) != models.EmbeddingVectorDimensions {
		return nil, false, fmt.Errorf("%w: got %d, want %d", ErrEmbeddingDimensionMismatch, len(queryEmbedding), models.EmbeddingVectorDimensions)
	}

	queryVec := pgvector.NewVector(queryEmbedding)

	fetchLimit := min(limit*nearestOverFetchFactor, maxNearestFetchLimit)

	dbTx, err := r.beginNearestTx(ctx)
	if err != nil {
		return nil, false, err
	}

	defer rollbackQuietly(ctx, dbTx, "nearest feedback records: rollback failed")

	var rows pgx.Rows
	if excludeID == nil {
		rows, err = dbTx.Query(ctx, `
			SELECT e.feedback_record_id, (e.embedding <=> $1) AS distance,
				COALESCE(fr.field_label, ''), fr.value_text
			FROM embeddings e
			INNER JOIN feedback_records fr ON fr.id = e.feedback_record_id
			WHERE e.model = $2 AND fr.tenant_id = $3
			  AND e.model NOT LIKE 'taxonomy:%'
			ORDER BY (e.embedding <=> $1), e.feedback_record_id
			LIMIT $4`, queryVec, model, tenantID, fetchLimit)
	} else {
		rows, err = dbTx.Query(ctx, `
			SELECT e.feedback_record_id, (e.embedding <=> $1) AS distance,
				COALESCE(fr.field_label, ''), fr.value_text
			FROM embeddings e
			INNER JOIN feedback_records fr ON fr.id = e.feedback_record_id
			WHERE e.model = $2 AND fr.tenant_id = $3 AND e.feedback_record_id != $4
			  AND e.model NOT LIKE 'taxonomy:%'
			ORDER BY (e.embedding <=> $1), e.feedback_record_id
			LIMIT $5`, queryVec, model, tenantID, *excludeID, fetchLimit)
	}

	if err != nil {
		return nil, false, fmt.Errorf("nearest feedback records: %w", err)
	}

	defer rows.Close()

	var (
		results  []models.FeedbackRecordWithScore
		rowCount int
	)

	brokeWithFullPage := false

	for rows.Next() {
		rowCount++

		var (
			row       models.FeedbackRecordWithScore
			valueText *string
		)
		if err := rows.Scan(&row.FeedbackRecordID, &row.Distance, &row.FieldLabel, &valueText); err != nil {
			return nil, false, fmt.Errorf("scan feedback record with score: %w", err)
		}

		if valueText != nil {
			row.ValueText = *valueText
		}

		// Derive the display score in Go rather than in SQL: computing it there evaluated the
		// <=> distance operator a second time per row. Distance is what the query orders/cursors by.
		row.Score = 1 - row.Distance

		if row.Score >= minScore {
			results = append(results, row)
			if len(results) >= limit {
				brokeWithFullPage = true

				break
			}
		}
	}

	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterating nearest: %w", err)
	}

	// Close rows before Commit so the connection is not busy (avoids "conn busy" when breaking early from the loop).
	rows.Close()

	if err := dbTx.Commit(ctx); err != nil {
		slog.Error("nearest feedback records: commit failed", "error", err)

		return nil, false, fmt.Errorf("commit: %w", err)
	}

	hasMore := brokeWithFullPage || rowCount >= fetchLimit

	return results, hasMore, nil
}

// NearestFeedbackRecordsByEmbeddingAfterCursor returns the next page of nearest neighbors after the given
// cursor (lastDistance, lastFeedbackRecordID). Order is by (distance ASC, feedback_record_id ASC). minScore
// is applied in application code; query settings match NearestFeedbackRecordsByEmbedding. The cursor's
// lastDistance is the exact distance the previous page selected (not re-derived from the score), so the
// keyset comparison matches the stored ordering bit-for-bit.
func (r *EmbeddingsRepository) NearestFeedbackRecordsByEmbeddingAfterCursor(
	ctx context.Context, model string, queryEmbedding []float32, tenantID string, limit int,
	lastDistance float64, lastFeedbackRecordID uuid.UUID, excludeID *uuid.UUID, minScore float64,
) ([]models.FeedbackRecordWithScore, bool, error) {
	if len(queryEmbedding) != models.EmbeddingVectorDimensions {
		return nil, false, fmt.Errorf("%w: got %d, want %d", ErrEmbeddingDimensionMismatch, len(queryEmbedding), models.EmbeddingVectorDimensions)
	}

	queryVec := pgvector.NewVector(queryEmbedding)

	fetchLimit := min(limit*nearestOverFetchFactor, maxNearestFetchLimit)

	dbTx, err := r.beginNearestTx(ctx)
	if err != nil {
		return nil, false, err
	}

	defer rollbackQuietly(ctx, dbTx, "nearest feedback records after cursor: rollback failed")

	var rows pgx.Rows
	if excludeID == nil {
		rows, err = dbTx.Query(ctx, `
			SELECT e.feedback_record_id, (e.embedding <=> $1) AS distance,
				COALESCE(fr.field_label, ''), fr.value_text
			FROM embeddings e
			INNER JOIN feedback_records fr ON fr.id = e.feedback_record_id
			WHERE e.model = $2 AND fr.tenant_id = $3
			  AND e.model NOT LIKE 'taxonomy:%'
			  AND ((e.embedding <=> $1), e.feedback_record_id) > ($4, $5)
			ORDER BY (e.embedding <=> $1), e.feedback_record_id
			LIMIT $6`, queryVec, model, tenantID, lastDistance, lastFeedbackRecordID, fetchLimit)
	} else {
		rows, err = dbTx.Query(ctx, `
			SELECT e.feedback_record_id, (e.embedding <=> $1) AS distance,
				COALESCE(fr.field_label, ''), fr.value_text
			FROM embeddings e
			INNER JOIN feedback_records fr ON fr.id = e.feedback_record_id
			WHERE e.model = $2 AND fr.tenant_id = $3 AND e.feedback_record_id != $4
			  AND e.model NOT LIKE 'taxonomy:%'
			  AND ((e.embedding <=> $1), e.feedback_record_id) > ($5, $6)
			ORDER BY (e.embedding <=> $1), e.feedback_record_id
			LIMIT $7`, queryVec, model, tenantID, *excludeID, lastDistance, lastFeedbackRecordID, fetchLimit)
	}

	if err != nil {
		return nil, false, fmt.Errorf("nearest feedback records after cursor: %w", err)
	}

	defer rows.Close()

	var (
		results  []models.FeedbackRecordWithScore
		rowCount int
	)

	brokeWithFullPage := false

	for rows.Next() {
		rowCount++

		var (
			row       models.FeedbackRecordWithScore
			valueText *string
		)
		if err := rows.Scan(&row.FeedbackRecordID, &row.Distance, &row.FieldLabel, &valueText); err != nil {
			return nil, false, fmt.Errorf("scan feedback record with score: %w", err)
		}

		if valueText != nil {
			row.ValueText = *valueText
		}

		// Derive the display score in Go rather than in SQL: computing it there evaluated the
		// <=> distance operator a second time per row. Distance is what the query orders/cursors by.
		row.Score = 1 - row.Distance

		if row.Score >= minScore {
			results = append(results, row)
			if len(results) >= limit {
				brokeWithFullPage = true

				break
			}
		}
	}

	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterating nearest after cursor: %w", err)
	}

	// Close rows before Commit so the connection is not busy.
	rows.Close()

	if err := dbTx.Commit(ctx); err != nil {
		slog.Error("nearest feedback records after cursor: commit failed", "error", err)

		return nil, false, fmt.Errorf("commit: %w", err)
	}

	hasMore := brokeWithFullPage || rowCount >= fetchLimit

	return results, hasMore, nil
}

// hnswGUCUnsupportedSQLStates are the Postgres error codes for an unknown/invalid configuration
// parameter name: an unrecognized GUC in a reserved prefix (hnsw.*) is reported as 42602
// (invalid_name), and some versions use 42704 (undefined_object). Only these — a genuinely
// version-unsupported GUC (pgvector < 0.8) — should permanently latch the iterative-scan fallback.
var hnswGUCUnsupportedSQLStates = map[string]bool{"42602": true, "42704": true}

// beginNearestTx starts the transaction for a nearest-neighbor query and applies the HNSW query
// settings: ef_search, and iterative scan so the index keeps yielding candidates until LIMIT is
// satisfied rather than stopping at ef_search pre-filter rows. On a server without the
// iterative-scan GUC (pgvector < 0.8) the failed SET aborts the transaction, so it latches the
// fallback, rolls back, and rebuilds the transaction without it (warning once).
func (r *EmbeddingsRepository) beginNearestTx(ctx context.Context) (pgx.Tx, error) {
	dbTx, err := r.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}

	// SET LOCAL does not support bound parameters; values are package constants.
	if _, err := dbTx.Exec(ctx, fmt.Sprintf("SET LOCAL hnsw.ef_search = %d", hnswEfSearch)); err != nil {
		rollbackQuietly(ctx, dbTx, "nearest feedback records: setup rollback failed")

		return nil, fmt.Errorf("set hnsw.ef_search: %w", err)
	}

	if !r.iterativeScanUnavailable.Load() {
		if _, err := dbTx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = "+hnswIterativeScanMode); err != nil {
			rollbackQuietly(ctx, dbTx, "nearest feedback records: setup rollback failed")

			// Only latch on a genuinely-unsupported GUC (pgvector < 0.8). A transient failure must
			// not permanently degrade recall for the process's life — surface it so this query fails
			// and the next call retries the iterative-scan path.
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || !hnswGUCUnsupportedSQLStates[pgErr.Code] {
				return nil, fmt.Errorf("set hnsw.iterative_scan: %w", err)
			}

			r.iterativeScanUnavailable.Store(true)
			r.iterativeScanWarn.Do(func() {
				slog.Warn("hnsw.iterative_scan unavailable (pgvector < 0.8?); "+
					"semantic search recall is capped at ef_search candidates per query",
					"error", err)
			})

			return r.beginNearestTx(ctx)
		}
	}

	return dbTx, nil
}
