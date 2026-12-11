package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func setTaxonomyAutomation(t *testing.T, fixture classificationJobFixture, enabled bool) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := fixture.harness.db.Exec(ctx, `DELETE FROM tenant_settings WHERE tenant_id=$1`, fixture.tenant)
		require.NoError(t, err)
	})
	requestTaxonomyJSON(t.Context(), t, http.MethodPatch,
		fixture.harness.server.URL+"/v1/tenants/"+fixture.tenant+"/settings", fixture.harness.apiKey,
		map[string]any{
			"taxonomy_automation_enabled": enabled,
			"taxonomy_automation_expected_updated_at": currentAutomationTimestamp(
				t.Context(), t,
				fixture.harness.server.URL+"/v1/tenants/"+fixture.tenant+"/settings",
				fixture.harness.apiKey,
			),
		}, http.StatusOK, nil)
}

func insertIncomingRecord(t *testing.T, fixture classificationJobFixture) uuid.UUID {
	t.Helper()

	return insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
}

func TestTaxonomyIncomingRollbackHasNoGhostWork(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-rollback")
	setTaxonomyAutomation(t, fixture, true)
	transaction, err := fixture.harness.db.Begin(t.Context())
	require.NoError(t, err)
	_, err = transaction.Exec(t.Context(), `INSERT INTO feedback_records
 (source_type,field_id,field_type,value_text,tenant_id,submission_id)
 VALUES('api','feedback','text','Login was confusing',$1,$2)`, fixture.tenant, uuid.NewString())
	require.NoError(t, err)
	require.NoError(t, transaction.Rollback(t.Context()))
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, job)
	insertIncomingRecord(t, fixture)
	job, err = fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job, "the committed positive control must produce work")
	require.Equal(t, int64(1), job.RecordCount)
}

func TestTaxonomyIncomingFiniteBatchLeavesLaterArrivals(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-cutoff")
	setTaxonomyAutomation(t, fixture, true)

	for range models.TaxonomyClassifyRecordLimit + 1 {
		insertIncomingRecord(t, fixture)
	}

	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, int64(models.TaxonomyClassifyRecordLimit), job.RecordCount)
	later := insertIncomingRecord(t, fixture)
	coalesced, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, coalesced, "one finite incoming manifest owns a dataset at a time")
	client, dispatched := observedClassificationClient(t, fixture)
	worker := newTaxonomyTestJobs(fixture.jobs, client)
	finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, job.ID)
	requireTaxonomyCheckpoint(t, err)
	require.True(t, finished)
	first := nextDispatchedClassification(t, dispatched)
	require.Len(t, first.Records, models.TaxonomyClassifyRecordLimit)

	for _, record := range first.Records {
		require.NotEqual(t, later, record.ID)
	}

	next, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, int64(2), next.RecordCount)
	finished, err = worker.ProcessBatch(t.Context(), fixture.tenant, next.ID)
	requireTaxonomyCheckpoint(t, err)
	require.True(t, finished)
	second := nextDispatchedClassification(t, dispatched)
	require.Len(t, second.Records, 2)
	require.True(t, second.Records[0].ID == later || second.Records[1].ID == later)
	empty, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, empty, "all committed arrivals are acknowledged exactly once")
}

func TestTaxonomyIncomingAuxiliaryChangesAndNoopWrites(t *testing.T) {
	for _, field := range []string{"field_label", "value_text_translated"} {
		t.Run(field, func(t *testing.T) {
			fixture := newLiveClassificationFixture(t, "incoming-auxiliary")
			setTaxonomyAutomation(t, fixture, true)
			record := insertIncomingRecord(t, fixture)
			client, dispatched := observedClassificationClient(t, fixture)
			worker := newTaxonomyTestJobs(fixture.jobs, client)
			job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.NotNil(t, job)
			finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, job.ID)
			requireTaxonomyCheckpoint(t, err)
			require.True(t, finished)
			nextDispatchedClassification(t, dispatched)
			_, err = fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records SET updated_at=clock_timestamp()
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, record)
			require.NoError(t, err)
			noop, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.Nil(t, noop, "derived or bookkeeping writes must not recursively classify")
			// The identifiers come exclusively from the two fixed cases above.
			_, err = fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records SET `+field+`='Updated matching aid'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, record)
			require.NoError(t, err)
			next, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
			require.NoError(t, err)

			if field == "value_text_translated" {
				require.Nil(t, next, "translation enrichment cannot create new classification work")
			} else {
				require.NotNil(t, next)
				require.Equal(t, int64(1), next.RecordCount)
			}
		})
	}
}

func TestTaxonomyIncomingFailureDoesNotRestartProviderForever(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-failed")
	setTaxonomyAutomation(t, fixture, true)
	record := insertIncomingRecord(t, fixture)
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)

	var calls atomic.Int32

	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(`{}`))
	}))

	worker := newTaxonomyTestJobs(fixture.jobs, client)
	for range 5 {
		_, err = worker.ProcessBatch(t.Context(), fixture.tenant, job.ID)
		requireTaxonomyCheckpoint(t, err)
	}

	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", status.State)
	require.Equal(t, int32(5), calls.Load())

	for range 2 {
		next, prepareErr := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
		require.NoError(t, prepareErr)
		require.Nil(t, next, "an exhausted source version requires a manual retry or a new input")
	}

	_, err = fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records SET field_label='New question'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, record)
	require.NoError(t, err)
	next, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, next)
}

func TestTaxonomyRefreshAcknowledgesOnlyItsFrozenSourceVersions(t *testing.T) {
	fixture := newClassificationJobFixture(t, "refresh-acknowledge")
	setTaxonomyAutomation(t, fixture, true)
	later := insertIncomingRecord(t, fixture)
	client, dispatched := observedClassificationClient(t, fixture)
	finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	requireTaxonomyCheckpoint(t, err)
	require.True(t, finished)
	nextDispatchedClassification(t, dispatched)
	next, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, int64(1), next.RecordCount, "Refresh consumes its snapshot, leaving later arrivals")
	finished, err = newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, next.ID)
	requireTaxonomyCheckpoint(t, err)
	require.True(t, finished)
	input := nextDispatchedClassification(t, dispatched)
	require.Len(t, input.Records, 1)
	require.Equal(t, later, input.Records[0].ID)
}

func TestTaxonomyIncomingSourceChangeDuringComputeIsRequeued(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-source-stale")
	setTaxonomyAutomation(t, fixture, true)
	record := insertIncomingRecord(t, fixture)
	job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		_, updateErr := fixture.harness.db.Exec(request.Context(), `UPDATE feedback_records SET field_label='Changed while computing'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, record)
		assert.NoError(t, updateErr)
		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	requireTaxonomyCheckpoint(t, err)
	require.True(t, finished)
	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", status.State)
	next, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.NotEqual(t, job.ID, next.ID)
}
