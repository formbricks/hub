package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/datatypes"
	"github.com/formbricks/hub/internal/models"
)

const batchCreatePath = "/v1/feedback-records/batch-create"

type batchCreateResponse struct {
	Results []struct {
		Status string                `json:"status"`
		Record models.FeedbackRecord `json:"record"`
	} `json:"results"`
	CreatedCount   int `json:"created_count"`
	DuplicateCount int `json:"duplicate_count"`
}

func batchRecord(submissionID, fieldID string, extra map[string]any) map[string]any {
	record := map[string]any{
		"source_type":   "formbricks",
		"submission_id": submissionID,
		"field_id":      fieldID,
		"field_type":    "text",
		"value_text":    "batch create " + fieldID,
	}

	maps.Copy(record, extra)

	return record
}

func postBatchCreate(
	ctx context.Context, t *testing.T, client *http.Client, serverURL, tenantID string, records ...map[string]any,
) (int, []byte) {
	t.Helper()

	return doTenantLockRequest(ctx, t, client, http.MethodPost, serverURL+batchCreatePath,
		map[string]any{"tenant_id": tenantID, "records": records})
}

// batchCreateOK posts a batch and decodes its 200 response.
func batchCreateOK(
	ctx context.Context, t *testing.T, client *http.Client, serverURL, tenantID string, records ...map[string]any,
) batchCreateResponse {
	t.Helper()

	status, body := postBatchCreate(ctx, t, client, serverURL, tenantID, records...)

	require.Equal(t, http.StatusOK, status, "body: %s", string(body))

	var resp batchCreateResponse
	require.NoError(t, json.Unmarshal(body, &resp))

	return resp
}

// doBatchCreateRaw posts a batch and returns the response itself, for assertions on headers.
func doBatchCreateRaw(
	ctx context.Context, t *testing.T, client *http.Client, serverURL, tenantID string, records ...map[string]any,
) *http.Response {
	t.Helper()

	raw, err := json.Marshal(map[string]any{"tenant_id": tenantID, "records": records})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL+batchCreatePath, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	require.NoError(t, err)

	return resp
}

func readBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return body
}

func problemParamNames(t *testing.T, body []byte) []string {
	t.Helper()

	var problem struct {
		InvalidParams []struct {
			Name string `json:"name"`
		} `json:"invalid_params"`
	}
	require.NoError(t, json.Unmarshal(body, &problem), "body: %s", string(body))

	names := make([]string, 0, len(problem.InvalidParams))
	for _, param := range problem.InvalidParams {
		names = append(names, param.Name)
	}

	return names
}

func countTenantRecords(ctx context.Context, t *testing.T, client *http.Client, serverURL, tenantID string) int {
	t.Helper()

	status, body := doTenantLockRequest(ctx, t, client, http.MethodGet,
		serverURL+"/v1/feedback-records/count?tenant_id="+tenantID, nil)
	require.Equal(t, http.StatusOK, status, "body: %s", string(body))

	var count struct {
		Count int `json:"count"`
	}
	require.NoError(t, json.Unmarshal(body, &count))

	return count.Count
}

// TestBatchCreateFeedbackRecords covers POST /v1/feedback-records/batch-create end to end against
// Postgres: every value type round-trips as a single create stores it, duplicates of stored
// records are reported with the stored record, and an invalid batch writes nothing.
func TestBatchCreateFeedbackRecords(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()
	client := &http.Client{}

	t.Run("creates every value type and matches a single create", func(t *testing.T) {
		tenantID := "batch-create-" + uuid.NewString()
		submissionID := uuid.NewString()
		collectedAt := "2026-03-04T05:06:07.123456Z"

		records := []map[string]any{
			batchRecord(submissionID, "text", map[string]any{
				"collected_at": collectedAt, "field_label": "Label", "field_group_id": "g1",
				"field_group_label": "Group", "language": "de", "user_id": "user-1", "value_id": "v-1",
				"source_id": "src-1", "source_name": "Source", "metadata": map[string]any{"k": "v", "n": 1.5},
			}),
			{"source_type": "formbricks", "submission_id": submissionID, "field_id": "nps", "field_type": "nps", "value_number": 9},
			{"source_type": "formbricks", "submission_id": submissionID, "field_id": "bool", "field_type": "boolean", "value_boolean": true},
			{
				"source_type": "formbricks", "submission_id": submissionID, "field_id": "date", "field_type": "date",
				"value_date": "2026-01-02T00:00:00Z",
			},
		}

		before := time.Now().Add(-time.Minute)
		resp := batchCreateOK(ctx, t, client, server.URL, tenantID, records...)

		assert.Equal(t, 4, resp.CreatedCount)
		assert.Equal(t, 0, resp.DuplicateCount)
		require.Len(t, resp.Results, 4)

		for i, result := range resp.Results {
			assert.Equal(t, "created", result.Status)
			assert.Equal(t, tenantID, result.Record.TenantID)
			assert.Equal(t, records[i]["field_id"], result.Record.FieldID, "results come back in request order")

			// The batch response is exactly what GET returns for the stored row.
			status, body := doTenantLockRequest(ctx, t, client, http.MethodGet,
				server.URL+"/v1/feedback-records/"+result.Record.ID.String(), nil)
			require.Equal(t, http.StatusOK, status, "body: %s", string(body))

			var stored models.FeedbackRecord
			require.NoError(t, json.Unmarshal(body, &stored))
			assert.Equal(t, stored, result.Record)
		}

		text := resp.Results[0].Record
		assert.Equal(t, collectedAt, text.CollectedAt.UTC().Format(time.RFC3339Nano))
		assert.JSONEq(t, `{"k":"v","n":1.5}`, string(text.Metadata))
		require.NotNil(t, text.ValueID)
		assert.Equal(t, "v-1", *text.ValueID)

		require.NotNil(t, resp.Results[1].Record.ValueNumber)
		assert.InDelta(t, 9.0, *resp.Results[1].Record.ValueNumber, 0)
		require.NotNil(t, resp.Results[2].Record.ValueBoolean)
		assert.True(t, *resp.Results[2].Record.ValueBoolean)
		require.NotNil(t, resp.Results[3].Record.ValueDate)
		assert.Equal(t, "2026-01-02T00:00:00Z", resp.Results[3].Record.ValueDate.UTC().Format(time.RFC3339))

		// A record without collected_at defaults to now, as on a single create. Bounded on both sides:
		// a time-zone shift would move it hours either way.
		after := time.Now().Add(time.Minute)
		defaulted := resp.Results[1].Record.CollectedAt
		assert.True(t, defaulted.After(before) && defaulted.Before(after),
			"collected_at defaults to now, got %s", defaulted)
		assert.Nil(t, resp.Results[1].Record.Metadata)
	})

	t.Run("stores offset timestamps at the same instant as a single create", func(t *testing.T) {
		tenantID := "batch-create-" + uuid.NewString()
		extra := map[string]any{
			"collected_at": "2026-01-01T10:00:00+02:00",
			"field_type":   "date",
			"value_date":   "2026-06-30T23:30:00-05:00",
		}

		status, body := doTenantLockRequest(ctx, t, client, http.MethodPost, server.URL+"/v1/feedback-records",
			map[string]any{
				"tenant_id": tenantID, "source_type": "formbricks", "submission_id": "single", "field_id": "d",
				"field_type": "date", "collected_at": extra["collected_at"], "value_date": extra["value_date"],
			})
		require.Equal(t, http.StatusCreated, status, "body: %s", string(body))

		var single models.FeedbackRecord
		require.NoError(t, json.Unmarshal(body, &single))

		batch := batchCreateOK(ctx, t, client, server.URL, tenantID, batchRecord("batch", "d", extra)).Results[0].Record

		assert.True(t, single.CollectedAt.Equal(time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)), "single: %s", single.CollectedAt)
		assert.True(t, batch.CollectedAt.Equal(single.CollectedAt), "batch %s, single %s", batch.CollectedAt, single.CollectedAt)
		require.NotNil(t, batch.ValueDate)
		require.NotNil(t, single.ValueDate)
		assert.True(t, batch.ValueDate.Equal(*single.ValueDate), "batch %s, single %s", *batch.ValueDate, *single.ValueDate)
	})

	t.Run("reports stored records as duplicates and creates the rest", func(t *testing.T) {
		tenantID := "batch-create-" + uuid.NewString()
		submissionID := uuid.NewString()

		first := batchCreateOK(ctx, t, client, server.URL, tenantID,
			batchRecord(submissionID, "q1", nil))
		stored := first.Results[0].Record

		// A retry carrying different content must not overwrite the stored record.
		resp := batchCreateOK(ctx, t, client, server.URL, tenantID,
			batchRecord(submissionID, "q0", nil),
			batchRecord(submissionID, "q1", map[string]any{"value_text": "changed"}),
			batchRecord(submissionID, "q2", nil))

		assert.Equal(t, 2, resp.CreatedCount)
		assert.Equal(t, 1, resp.DuplicateCount)
		assert.Equal(t, []string{"created", "duplicate", "created"},
			[]string{resp.Results[0].Status, resp.Results[1].Status, resp.Results[2].Status})
		assert.Equal(t, stored, resp.Results[1].Record, "a duplicate carries the stored record, unchanged")
		assert.Equal(t, 3, countTenantRecords(ctx, t, client, server.URL, tenantID))

		// The same key in another tenant is not a duplicate of this one's record, and a duplicate there
		// answers with that tenant's own record, never this one's.
		otherTenant := "other-" + tenantID
		other := batchCreateOK(ctx, t, client, server.URL, otherTenant,
			batchRecord(submissionID, "q1", map[string]any{"value_text": "other tenant"}))
		assert.Equal(t, 1, other.CreatedCount)

		otherRetry := batchCreateOK(ctx, t, client, server.URL, otherTenant, batchRecord(submissionID, "q1", nil))
		require.Equal(t, 1, otherRetry.DuplicateCount)
		assert.Equal(t, other.Results[0].Record, otherRetry.Results[0].Record)
		assert.Equal(t, otherTenant, otherRetry.Results[0].Record.TenantID)
		assert.NotEqual(t, stored.ID, otherRetry.Results[0].Record.ID)
	})

	t.Run("an all-duplicate retry writes nothing", func(t *testing.T) {
		tenantID := "batch-create-" + uuid.NewString()
		records := []map[string]any{batchRecord("s1", "q1", nil), batchRecord("s1", "q2", nil)}

		first := batchCreateOK(ctx, t, client, server.URL, tenantID, records...)
		retry := batchCreateOK(ctx, t, client, server.URL, tenantID, records...)

		assert.Equal(t, 0, retry.CreatedCount)
		assert.Equal(t, 2, retry.DuplicateCount)

		for i := range records {
			assert.Equal(t, first.Results[i].Record, retry.Results[i].Record)
		}
	})

	t.Run("invalid batches write nothing", func(t *testing.T) {
		tenantID := "batch-create-" + uuid.NewString()

		cases := map[string]struct {
			records   []map[string]any
			wantParam string
		}{
			"duplicate key within the batch": {
				records:   []map[string]any{batchRecord("s1", "q1", nil), batchRecord("s1", "q2", nil), batchRecord("s1", "q1", nil)},
				wantParam: "records[2].field_id",
			},
			"one invalid record": {
				records:   []map[string]any{batchRecord("s1", "q1", nil), batchRecord("s1", "q2", map[string]any{"value_number": 1e16})},
				wantParam: "records[1].value_number",
			},
			"metadata outside the numeric range": {
				records: []map[string]any{
					batchRecord("s1", "q1", nil),
					batchRecord("s1", "q2", map[string]any{"metadata": json.RawMessage(`{"n":1e1000000}`)}),
				},
				wantParam: "records[1].metadata",
			},
			"metadata outside the numeric range after valid and absent metadata": {
				records: []map[string]any{
					batchRecord("s2", "q1", nil),
					batchRecord("s2", "q2", map[string]any{"metadata": map[string]any{"n": 1.5}}),
					batchRecord("s2", "q3", map[string]any{"metadata": json.RawMessage(`{"a":[1,{"n":-1e1000000}]}`)}),
				},
				wantParam: "records[2].metadata",
			},
		}

		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				status, body := postBatchCreate(ctx, t, client, server.URL, tenantID, tc.records...)
				require.Equal(t, http.StatusBadRequest, status, "body: %s", string(body))
				assert.Contains(t, problemParamNames(t, body), tc.wantParam)
			})
		}

		assert.Zero(t, countTenantRecords(ctx, t, client, server.URL, tenantID))
	})

	t.Run("accepts the documented maximum of records", func(t *testing.T) {
		tenantID := "batch-create-" + uuid.NewString()
		records := make([]map[string]any, models.MaxBatchCreateFeedbackRecords)

		for i := range records {
			records[i] = batchRecord(uuid.NewString(), fmt.Sprintf("q%d", i), nil)
		}

		resp := batchCreateOK(ctx, t, client, server.URL, tenantID, records...)
		assert.Equal(t, models.MaxBatchCreateFeedbackRecords, resp.CreatedCount)
		assert.Equal(t, models.MaxBatchCreateFeedbackRecords, countTenantRecords(ctx, t, client, server.URL, tenantID))
	})
}

// TestBatchCreateConcurrentOverlappingBatches races full batches over the same keys, half of them
// in reverse order. Every key must be created exactly once, every response must carry that one row,
// and no request may fail. An insert waits on a concurrent batch's uncommitted row with the same key
// until that batch commits, so two batches that took their keys in opposite orders would deadlock
// (40P01, a 500) unless every batch inserts in one global order.
func TestBatchCreateConcurrentOverlappingBatches(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()
	client := &http.Client{}
	tenantID := "batch-create-race-" + uuid.NewString()

	const (
		rounds  = 10
		workers = 8
		keys    = models.MaxBatchCreateFeedbackRecords
	)

	for round := range rounds {
		submissionID := uuid.NewString()

		records := make([]map[string]any, keys)
		for i := range records {
			records[i] = batchRecord(submissionID, fmt.Sprintf("q%03d", i), nil)
		}

		responses := make([]batchCreateResponse, workers)

		var workersDone sync.WaitGroup
		for worker := range workers {
			workersDone.Go(func() {
				ordered := slices.Clone(records)
				if worker%2 == 1 {
					slices.Reverse(ordered)
				}

				status, body := postBatchCreate(ctx, t, client, server.URL, tenantID, ordered...)
				assert.Equal(t, http.StatusOK, status, "round %d worker %d body: %s", round, worker, string(body))

				if status == http.StatusOK {
					assert.NoError(t, json.Unmarshal(body, &responses[worker]))
				}
			})
		}

		workersDone.Wait()

		if t.Failed() {
			return
		}

		createdByKey := map[string]int{}
		idByKey := map[string]uuid.UUID{}

		for worker, resp := range responses {
			require.Len(t, resp.Results, keys)

			for position, result := range resp.Results {
				// Rows are inserted in key order, so results must be mapped back to this worker's
				// request order, reversed or not.
				requested := position
				if worker%2 == 1 {
					requested = keys - 1 - position
				}

				key := result.Record.FieldID
				assert.Equal(t, records[requested]["field_id"], key,
					"round %d worker %d: result %d must answer request item %d", round, worker, position, requested)

				if result.Status == "created" {
					createdByKey[key]++
				}

				if id, seen := idByKey[key]; seen {
					assert.Equal(t, id, result.Record.ID, "every response must carry the one stored row for %s", key)
				} else {
					idByKey[key] = result.Record.ID
				}
			}
		}

		require.Len(t, createdByKey, keys, "round %d: every key must be created", round)

		for key, created := range createdByKey {
			assert.Equal(t, 1, created, "round %d: key %s must be created exactly once", round, key)
		}
	}

	assert.Equal(t, rounds*keys, countTenantRecords(ctx, t, client, server.URL, tenantID))
}

// TestBatchCreateRejectedDuringPurge proves a batch create takes the tenant write lock: while a
// purge holds it the whole batch is refused with a retryable 409 carrying Retry-After, and nothing
// is written or published. Other tenants keep writing.
func TestBatchCreateRejectedDuringPurge(t *testing.T) {
	recorder := &tenantDataEventRecorder{}

	server, cleanup := setupTestServerWithEventProviders(t, recorder)
	defer cleanup()

	ctx := context.Background()
	db := newTenantLockDB(ctx, t)
	client := &http.Client{}
	tenantA := "batch-create-purge-" + uuid.NewString()
	tenantB := "batch-create-purge-" + uuid.NewString()

	release := holdTenantWriteLock(ctx, t, db, tenantA, false)
	defer release()

	resp := doBatchCreateRaw(ctx, t, client, server.URL, tenantA, batchRecord("s1", "q1", nil), batchRecord("s1", "q2", nil))
	defer func() { _ = resp.Body.Close() }()

	body := readBody(t, resp)
	requireTenantWriteConflict(t, resp.StatusCode, body)
	assert.Equal(t, "5", resp.Header.Get("Retry-After"), "a tenant write conflict tells the client when to retry")

	status, body := postBatchCreate(ctx, t, client, server.URL, tenantB, batchRecord("s1", "q1", nil))
	require.Equal(t, http.StatusOK, status, "body: %s", string(body))

	release()

	assert.Zero(t, countTenantRecords(ctx, t, client, server.URL, tenantA), "a refused batch writes nothing")

	for _, event := range recorder.snapshotEvents() {
		if record, ok := event.Data.(*models.FeedbackRecord); ok {
			assert.NotEqual(t, tenantA, record.TenantID, "a refused batch publishes nothing")
		}
	}

	batchCreateOK(ctx, t, client, server.URL, tenantA, batchRecord("s1", "q1", nil))
}

// TestBatchCreateEmbeddingJobsCommitWithTheBatch carries ENG-2792's guarantee over to batches: the
// embedding jobs every created record owes commit in the batch's transaction or not at all, carry
// the event id of that record's published event, and duplicates owe nothing.
func TestBatchCreateEmbeddingJobsCommitWithTheBatch(t *testing.T) {
	items := func(submissionID string, fields ...string) []models.BatchCreateFeedbackRecordItem {
		out := make([]models.BatchCreateFeedbackRecordItem, len(fields))

		for i, field := range fields {
			text := "Very satisfied " + field
			out[i] = models.BatchCreateFeedbackRecordItem{
				SourceType: "formbricks", FieldID: field, FieldType: models.FieldTypeText,
				SubmissionID: submissionID, ValueText: &text,
			}
		}

		return out
	}

	t.Run("created records get their jobs and one event each; duplicates get neither", func(t *testing.T) {
		env := newTransactionalEnqueueEnv(t)
		publisher := &eventRecorder{}
		svc := env.service(env.riverClient(t), publisher)
		submissionID := "submission-" + uuid.NewString()

		first, err := svc.CreateFeedbackRecordsBatch(t.Context(), env.tenantID, items(submissionID, "q1"))
		require.NoError(t, err)

		existing := first.Results[0].Record
		jobsBefore := env.modelJobs(t)
		publisher.events = nil

		resp, err := svc.CreateFeedbackRecordsBatch(t.Context(), env.tenantID, items(submissionID, "q1", "q2", "q3"))
		require.NoError(t, err)
		require.Equal(t, 2, resp.CreatedCount)

		assert.Len(t, env.jobs(t, existing.ID), 2, "a duplicate owes no new jobs")
		assert.Equal(t, jobsBefore+4, env.modelJobs(t), "two created records owe two jobs each")

		require.Len(t, publisher.events, 2, "one event per created record")

		for i, event := range publisher.events {
			assert.Equal(t, datatypes.FeedbackRecordCreated, event.Type)

			record, ok := event.Data.(*models.FeedbackRecord)
			require.True(t, ok)
			assert.Equal(t, resp.Results[i+1].Record.ID, record.ID, "events follow request order")

			// Each created record owes exactly one job per configured model; a total of four could
			// otherwise hide one record's jobs queued twice and another's not at all.
			jobs := env.jobs(t, record.ID)

			jobModels := make([]string, len(jobs))
			for j, job := range jobs {
				jobModels[j] = job.model
				assert.Equal(t, event.ID.String(), job.eventID, "job must correlate with its record's event")
			}

			assert.ElementsMatch(t, []string{env.rawModel, env.taxModel}, jobModels,
				"record %s owes one job per model", record.FieldID)
		}
	})

	t.Run("failed enqueue rolls the whole batch back", func(t *testing.T) {
		env := newTransactionalEnqueueEnv(t)
		publisher := &eventRecorder{}
		svc := env.service(insertThenFailInserter{inner: env.riverClient(t)}, publisher)
		submissionID := "submission-" + uuid.NewString()

		_, err := svc.CreateFeedbackRecordsBatch(t.Context(), env.tenantID, items(submissionID, "q1", "q2"))
		require.ErrorIs(t, err, errEnqueueBoundary)

		assert.Zero(t, env.recordsWithSubmission(t, submissionID), "no record of a failed batch may commit")
		assert.Zero(t, env.modelJobs(t), "jobs inserted in the failed batch's transaction must not survive it")
		assert.Empty(t, publisher.events, "nothing is published for a batch that did not commit")
	})
}

// installVanishingDuplicateTrigger makes a conflicting row vanish between a batch's insert and its
// lookup of existing rows, deterministically. When tenantID's record "pause"/"q" is inserted, an
// AFTER ROW trigger (which runs after the statement's conflict checks) deletes the tenant's record
// "dup"/"q" inside the batch's own transaction, so the lookup that follows no longer sees the row
// the insert skipped. The deletion rolls back with the transaction, so "dup" is back for a retry.
// deletions bounds how many attempts lose the row; a sequence counts them because nextval is not
// rolled back. Everything is scoped to tenantID and dropped on cleanup.
func installVanishingDuplicateTrigger(ctx context.Context, t *testing.T, db *pgxpool.Pool, tenantID string, deletions int) {
	t.Helper()

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	function := pgx.Identifier{"batch_vanish_fn_" + suffix}.Sanitize()
	trigger := pgx.Identifier{"batch_vanish_trg_" + suffix}.Sanitize()
	seq := pgx.Identifier{"batch_vanish_seq_" + suffix}.Sanitize()
	tenant := "'" + strings.ReplaceAll(tenantID, "'", "''") + "'"

	statements := []string{
		`CREATE SEQUENCE ` + seq,
		`CREATE FUNCTION ` + function + `() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('` + strings.Trim(seq, `"`) + `') <= ` + strconv.Itoa(deletions) + ` THEN
				DELETE FROM feedback_records WHERE tenant_id = ` + tenant + ` AND submission_id = 'dup' AND field_id = 'q';
			END IF;
			RETURN NULL;
		END $$`,
		`CREATE TRIGGER ` + trigger + ` AFTER INSERT ON feedback_records FOR EACH ROW
			WHEN (NEW.tenant_id = ` + tenant + ` AND NEW.submission_id = 'pause')
			EXECUTE FUNCTION ` + function + `()`,
	}
	// Registered before anything is created, so a failed CREATE still drops what came before it.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		for _, drop := range []string{
			`DROP TRIGGER IF EXISTS ` + trigger + ` ON feedback_records`,
			`DROP FUNCTION IF EXISTS ` + function + `()`,
			`DROP SEQUENCE IF EXISTS ` + seq,
		} {
			if _, err := db.Exec(cleanupCtx, drop); err != nil {
				t.Errorf("%s: %v (the shared test database keeps it)", drop, err)
			}
		}
	})

	for _, statement := range statements {
		_, err := db.Exec(ctx, statement)
		require.NoError(t, err, statement)
	}
}

// TestBatchCreateConflictingRowDeletedConcurrently covers a row the insert conflicted with being
// deleted before the batch reads it back: the transaction is retried once, and a second loss is a
// retryable tenant_write_conflict that writes nothing, never a response missing a record.
func TestBatchCreateConflictingRowDeletedConcurrently(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()
	db := newTenantLockDB(ctx, t)
	client := &http.Client{}

	t.Run("one lost lookup retries and reports the row that is there", func(t *testing.T) {
		tenantID := "batch-create-vanish-" + uuid.NewString()
		seeded := batchCreateOK(ctx, t, client, server.URL, tenantID, batchRecord("dup", "q", nil))
		installVanishingDuplicateTrigger(ctx, t, db, tenantID, 1)

		resp := batchCreateOK(ctx, t, client, server.URL, tenantID,
			batchRecord("pause", "q", nil), batchRecord("dup", "q", nil))

		require.Len(t, resp.Results, 2)
		assert.Equal(t, "created", resp.Results[0].Status)
		assert.Equal(t, "duplicate", resp.Results[1].Status)
		assert.Equal(t, seeded.Results[0].Record.ID, resp.Results[1].Record.ID,
			"the retry answers with the row that exists, not a gap")
		assert.Equal(t, 1, countRows(ctx, t, db,
			`SELECT count(*) FROM feedback_records WHERE tenant_id = $1 AND submission_id = 'pause'`, tenantID),
			"the abandoned first attempt left no row behind")
	})

	t.Run("a second lost lookup is a retryable conflict that writes nothing", func(t *testing.T) {
		tenantID := "batch-create-vanish-" + uuid.NewString()
		seeded := batchCreateOK(ctx, t, client, server.URL, tenantID, batchRecord("dup", "q", nil))
		installVanishingDuplicateTrigger(ctx, t, db, tenantID, 2)

		resp := doBatchCreateRaw(ctx, t, client, server.URL, tenantID,
			batchRecord("pause", "q", nil), batchRecord("dup", "q", nil))
		defer func() { _ = resp.Body.Close() }()

		requireTenantWriteConflict(t, resp.StatusCode, readBody(t, resp))
		assert.Equal(t, "5", resp.Header.Get("Retry-After"))
		assert.Equal(t, 1, countTenantRecords(ctx, t, client, server.URL, tenantID), "only the seeded row remains")

		var id uuid.UUID
		require.NoError(t, db.QueryRow(ctx,
			`SELECT id FROM feedback_records WHERE tenant_id = $1 AND submission_id = 'dup'`, tenantID).Scan(&id))
		assert.Equal(t, seeded.Results[0].Record.ID, id)
	})
}
