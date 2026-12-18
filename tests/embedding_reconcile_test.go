package tests

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/config"
	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
	"github.com/formbricks/hub/pkg/database"
)

// TestListPendingEmbeddingIDsAppliesFailureAndJobRules exercises the real repair-selection query,
// for the taxonomy embedding, against River and
// enrichment failure state. Each exclusion is part of the safety contract: omitting one either
// duplicates provider work or permanently abandons recoverable records.
func TestListPendingEmbeddingIDsAppliesFailureAndJobRules(t *testing.T) {
	// Every exclusion must hold for any field type the live taxonomy path embeds, not only text:
	// categorical rows carry option labels and are repaired by the same query (ENG-2792).
	for _, fieldType := range []models.FieldType{models.FieldTypeText, models.FieldTypeCategorical} {
		t.Run(string(fieldType), func(t *testing.T) {
			testListPendingEmbeddingIDsAppliesFailureAndJobRules(t, fieldType)
		})
	}
}

// testListPendingEmbeddingIDsAppliesFailureAndJobRules seeds one record per selection case with the given field type
// and asserts which ones the repair query returns.
func testListPendingEmbeddingIDsAppliesFailureAndJobRules(t *testing.T, fieldType models.FieldType) {
	t.Helper()

	ctx := context.Background()
	cfg, err := config.Load()
	require.NoError(t, err)

	db, err := database.NewPostgresPool(ctx, cfg.Database.URL, database.WithPoolConfig(cfg.Database.PoolConfig()))
	require.NoError(t, err)

	// Registered before the data cleanup below: cleanups run last-in-first-out, so the
	// pool closes only after the fixtures are deleted. A deferred Close would run first.
	t.Cleanup(db.Close)

	embeddingsRepo := repository.NewEmbeddingsRepository(db)
	failuresRepo := repository.NewEnrichmentFailuresRepository(db)
	riverClient, err := river.NewClient(riverpgxv5.New(db), &river.Config{})
	require.NoError(t, err)

	tenantID := "embedding-reconcile-" + uuid.NewString()
	model := "taxonomy:reconcile-" + uuid.NewString()

	t.Cleanup(func() {
		_, _ = db.Exec(ctx, `DELETE FROM river_job WHERE args->>'feedback_record_id' IN (
			SELECT id::text FROM feedback_records WHERE tenant_id = $1
		)`, tenantID)
		_, _ = db.Exec(ctx, `DELETE FROM feedback_records WHERE tenant_id = $1`, tenantID)
	})

	seedValues := func(label, valueText, valueTextTranslated string) *models.FeedbackRecord {
		t.Helper()

		var record models.FeedbackRecord

		err := db.QueryRow(ctx, `
			INSERT INTO feedback_records (
				source_type, source_id, field_id, field_label, field_type,
				value_text, value_text_translated, tenant_id, submission_id, collected_at, metadata
			)
			VALUES ('formbricks', $1, 'feedback', 'Feedback', $6::field_type_enum,
			        $2, $3, $4, $5, '-infinity'::timestamptz,
			        CASE WHEN $6 = 'categorical' THEN
		        '{"question_type":"multipleChoiceSingle","answer_origin":"write_in"}'::jsonb ELSE '{}'::jsonb END)
			RETURNING id, tenant_id, updated_at`,
			"source-"+label, valueText, valueTextTranslated, tenantID, "submission-"+uuid.NewString(), string(fieldType),
		).Scan(&record.ID, &record.TenantID, &record.UpdatedAt)
		require.NoError(t, err)

		return &record
	}
	seed := func(label string) *models.FeedbackRecord {
		t.Helper()

		return seedValues(label, "raw "+label, "translated "+label)
	}

	eligible := seed("eligible")
	embedded := seed("already-embedded")
	activeJob := seed("active-job")
	terminalCurrent := seed("terminal-current")
	terminalOldModel := seed("terminal-old-model")
	terminalOldRevision := seed("terminal-old-revision")
	transientFailure := seed("transient-failure")
	transientRetryable := seed("transient-retryable")

	whitespaceOnly := make([]*models.FeedbackRecord, 0, 7)
	for i, value := range []string{"\t", "\n", "\r\n", "\v", "\f", "\u00a0", "\u3000"} {
		whitespaceOnly = append(whitespaceOnly, seedValues(
			fmt.Sprintf("whitespace-%d", i), value, value,
		))
	}

	vector := make([]float32, models.EmbeddingVectorDimensions)
	vector[0] = 0.5
	require.NoError(t, embeddingsRepo.Upsert(
		ctx, embedded.ID, model, models.EmbeddingInputKindTaxonomyTranslated, vector, nil))

	_, err = riverClient.Insert(ctx, service.FeedbackEmbeddingArgs{
		FeedbackRecordID: activeJob.ID,
		Model:            model,
		InputKind:        models.EmbeddingInputKindTaxonomyTranslated,
		ValueTextHash:    "live-event",
	}, &river.InsertOpts{Queue: service.EmbeddingsQueueName, MaxAttempts: 5})
	require.NoError(t, err)

	recordFailure := func(record *models.FeedbackRecord, contextKey string, terminal bool, reason string) {
		t.Helper()
		require.NoError(t, failuresRepo.RecordFailure(ctx, models.EnrichmentFailure{
			FeedbackRecordID: record.ID,
			TenantID:         tenantID,
			Enrichment:       models.EnrichmentNameTaxonomyEmbedding,
			Terminal:         terminal,
			Reason:           reason,
			Attempts:         5,
			ContextKey:       contextKey,
			SourceUpdatedAt:  &record.UpdatedAt,
		}))
	}

	recordFailure(terminalCurrent, model, true, string(huberrors.TerminalReasonContentFilter))
	recordFailure(terminalOldModel, "taxonomy:retired-model", true, string(huberrors.TerminalReasonContentFilter))
	recordFailure(terminalOldRevision, model, true, string(huberrors.TerminalReasonContentFilter))
	recordFailure(transientFailure, model, false, models.EnrichmentFailureReasonProviderError)
	recordFailure(transientRetryable, model, false, models.EnrichmentFailureReasonProviderError)
	_, err = db.Exec(ctx, `UPDATE feedback_record_enrichment_failures
		SET failed_at = NOW() - interval '1 hour'
		WHERE feedback_record_id = $1 AND enrichment = 'taxonomy_embedding'`, transientRetryable.ID)
	require.NoError(t, err)

	// Simulate an edit after the terminal failure. A marker tied to the old revision must not
	// suppress the new content, even though it was written for the same record and model.
	_, err = db.Exec(ctx, `UPDATE feedback_records SET updated_at = updated_at + interval '1 second' WHERE id = $1`,
		terminalOldRevision.ID)
	require.NoError(t, err)

	// This repository is shared by local integration runs, and a unique model makes every existing
	// fixture look missing, so the listing is sized to the whole pending set; bounded production
	// top-up is asserted in the service unit test.
	idsTargets := listAllPendingEmbeddingTargets(
		ctx, t, embeddingsRepo, model, models.EmbeddingInputKindTaxonomyTranslated, time.Now().Add(-15*time.Minute))

	ids := embeddingTargetIDs(idsTargets)

	got := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		got[id] = struct{}{}
	}

	for _, record := range []*models.FeedbackRecord{eligible, terminalOldModel, terminalOldRevision, transientRetryable} {
		assert.Contains(t, got, record.ID, "recoverable record %s must be selected", record.ID)
	}

	for _, record := range []*models.FeedbackRecord{embedded, activeJob, terminalCurrent, transientFailure} {
		assert.NotContains(t, got, record.ID, "already handled record %s must not be selected", record.ID)
	}

	for _, record := range whitespaceOnly {
		assert.NotContains(t, got, record.ID, "whitespace-only record %s must not be selected", record.ID)
	}
}

// TestPendingEmbeddingTargetsTakeTenantsInTurn pins the repair sweep's fairness (ENG-2794): one
// tenant's backlog must not fill the bounded sweep ahead of another tenant's records. The busy
// tenant here imported old history (an epoch collected_at, which the client controls) before the
// quiet tenant wrote anything, so ordering by collected_at or by write order would both put all of
// it first. Round-robin by tenant must instead return each quiet record before the busy tenant's
// third.
func TestPendingEmbeddingTargetsTakeTenantsInTurn(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.Load()
	require.NoError(t, err)

	db, err := database.NewPostgresPool(ctx, cfg.Database.URL, database.WithPoolConfig(cfg.Database.PoolConfig()))
	require.NoError(t, err)
	t.Cleanup(db.Close)

	busyTenant := "embedding-fair-busy-" + uuid.NewString()
	quietTenant := "embedding-fair-quiet-" + uuid.NewString()
	model := "fairness-" + uuid.NewString()

	t.Cleanup(func() {
		_, _ = db.Exec(context.Background(), `DELETE FROM feedback_records WHERE tenant_id = ANY($1)`,
			[]string{busyTenant, quietTenant})
	})

	seed := func(tenantID, collectedAt string) uuid.UUID {
		t.Helper()

		var id uuid.UUID
		require.NoError(t, db.QueryRow(ctx, `
			INSERT INTO feedback_records (
				source_type, field_id, field_label, field_type, value_text, tenant_id, submission_id, collected_at
			)
			VALUES ('formbricks', 'q1', 'How was it?', 'text', 'Needs a vector', $1, $2, $3::timestamptz)
			RETURNING id`, tenantID, "submission-"+uuid.NewString(), collectedAt).Scan(&id))

		return id
	}

	// The busy tenant's last write is backdated furthest, so ranking a tenant's records by
	// collected_at instead of id would move it to the front.
	busy := make([]uuid.UUID, 0, 6)
	for range 5 {
		busy = append(busy, seed(busyTenant, "1970-01-01"))
	}

	busy = append(busy, seed(busyTenant, "1900-01-01"))

	quiet := []uuid.UUID{seed(quietTenant, "2026-01-01"), seed(quietTenant, "2026-01-01")}

	// The sweep ranks a tenant's records by id. Before PostgreSQL 18 the bootstrap uuidv7() is only
	// ordered to the millisecond, so rows written in the same millisecond need not follow insert
	// order: rank the fixtures the way the query does.
	slices.SortFunc(busy, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })

	targets := listAllPendingEmbeddingTargets(
		ctx, t, repository.NewEmbeddingsRepository(db), model, models.EmbeddingInputKindRaw, time.Now())

	position := make(map[uuid.UUID]int, len(targets))
	for i, target := range targets {
		position[target.FeedbackRecordID] = i
	}

	for _, id := range append(append([]uuid.UUID{}, busy...), quiet...) {
		require.Contains(t, position, id, "every pending fixture must be selected")
	}

	for i := 1; i < len(busy); i++ {
		assert.Less(t, position[busy[i-1]], position[busy[i]], "a tenant's records stay in id order")
	}

	for _, id := range quiet {
		assert.Less(t, position[id], position[busy[2]],
			"the quiet tenant's records must come before the busy tenant's third")
	}

	// The same order holds under a bound that stops before the busy tenant's third record: the
	// LIMIT applies after the round-robin, so the quiet tenant is still reached.
	bounded, err := repository.NewEmbeddingsRepository(db).ListPendingEmbeddingTargets(
		ctx, model, models.EmbeddingInputKindRaw, time.Now(), position[busy[2]])
	require.NoError(t, err)

	boundedIDs := embeddingTargetIDs(bounded)
	assert.Subset(t, boundedIDs, quiet, "a bound below the busy backlog must still reach the quiet tenant")
	assert.NotContains(t, boundedIDs, busy[2])
}

// listAllPendingEmbeddingTargets lists the whole deployment-wide pending set for model, the way the
// repair sweep orders it. Each test uses a fresh model, so every record left in a shared database
// is pending too; sizing the limit from the count keeps a test's fixtures in the result however
// many other tenants that is.
func listAllPendingEmbeddingTargets(
	ctx context.Context, t *testing.T, repo *repository.EmbeddingsRepository, model string,
	kind models.EmbeddingInputKind, retryBefore time.Time,
) []models.EmbeddingTarget {
	t.Helper()

	count, err := repo.CountPendingEmbeddings(ctx, repository.PendingEmbeddingsFilter{
		Model: model, InputKind: kind, RetryBefore: retryBefore,
	})
	require.NoError(t, err)

	targets, err := repo.ListPendingEmbeddingTargets(ctx, model, kind, retryBefore, count+1)
	require.NoError(t, err)

	return targets
}

// repairSweepDepthFor returns a target depth that leaves a sweep room for every record pending
// for targets, on top of the repair jobs already queued. A test sweep sized this way reaches its
// own fixtures however many other tenants a reused database holds.
func repairSweepDepthFor(
	ctx context.Context, t *testing.T, repo *repository.EmbeddingsRepository, retryBefore time.Time,
	targets ...service.EmbeddingReconcileTarget,
) int {
	t.Helper()

	depth, err := repo.CountRunnableEmbeddingJobs(ctx, service.EmbeddingsReconcileQueueName)
	require.NoError(t, err)

	for _, target := range targets {
		pending, err := repo.CountPendingEmbeddings(ctx, repository.PendingEmbeddingsFilter{
			Model: target.Model, InputKind: target.InputKind, RetryBefore: retryBefore,
		})
		require.NoError(t, err)

		depth += pending
	}

	return depth + 1
}
