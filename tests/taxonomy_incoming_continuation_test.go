package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyIncomingCompletionDrainsFiniteBatchesWithoutAnotherSweep(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-completion-drain")
	setTaxonomyAutomation(t, fixture, true)
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO feedback_records
 (tenant_id,source_type,field_id,field_type,value_text,submission_id)
 SELECT $1::text,'api','feedback','text','Login was confusing',$1::text||'-'||i FROM generate_series(1,65)i`, fixture.tenant)
	require.NoError(t, err)

	dispatched := make(chan models.TaxonomyClassifyRequest, 8)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		dispatched <- input

		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	queue := newTaxonomyWorkerQueue(t, fixture, client)
	dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
	inserted, err := dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, inserted)
	// New work for another dataset must remain outside this dataset's completion callback.
	foreign := newLiveClassificationFixture(t, "incoming-completion-foreign")
	setTaxonomyAutomation(t, foreign, true)
	insertIncomingRecord(t, foreign)
	startTaxonomyQueue(t, queue)
	require.Eventually(t, func() bool {
		var count int

		err := fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_changes
WHERE tenant_id=$1`, fixture.tenant).Scan(&count)

		return err == nil && count == 0
	}, 8*time.Second, 20*time.Millisecond, "all65 answers must drain after one initial recovery sweep")
	require.Len(t, dispatched, 3)

	jobs := map[string]bool{}

	for _, size := range []int{32, 32, 1} {
		input := <-dispatched
		require.Equal(t, fixture.tenant, input.TenantID)
		require.Len(t, input.Records, size)
		jobs[input.JobID] = true
	}

	require.Len(t, jobs, 3, "every admission freezes a finite32-answer cutoff")

	var foreignJobs int
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_jobs
WHERE tenant_id=$1`, foreign.tenant).Scan(&foreignJobs))
	require.Zero(t, foreignJobs, "completion must not run a global admission sweep")
}

func TestTaxonomyIncomingContinuationRecoversAdmissionAfterQueueWriteFailure(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-enqueue-recovery")
	setTaxonomyAutomation(t, fixture, true)
	record := insertIncomingRecord(t, fixture)
	client, _ := observedClassificationClient(t, fixture)
	queue := newTaxonomyWorkerQueue(t, fixture, client)
	dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
	blocker, err := fixture.harness.db.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
	_, err = blocker.Exec(t.Context(), `LOCK TABLE river_job IN SHARE MODE`)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	inserted, err := dispatcher.DispatchTenant(ctx, fixture.tenant)

	cancel()
	require.Error(t, err, "a real blocked queue write must fail after admission commits")
	require.Zero(t, inserted)
	require.NoError(t, blocker.Rollback(t.Context()))

	var admitted int
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_jobs
 WHERE tenant_id=$1 AND kind='incoming' AND state='queued'`, fixture.tenant).Scan(&admitted))
	require.Equal(t, 1, admitted, "pending admission is durable despite the queue failure")
	inserted, err = dispatcher.DispatchTenant(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, 1, inserted, "a completion retry schedules the existing admission")
	inserted, err = dispatcher.DispatchTenant(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Zero(t, inserted, "in-flight scheduling remains coalesced")
	startTaxonomyQueue(t, queue)
	require.Eventually(t, func() bool {
		assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)

		return err == nil && len(assignments.Assignments) == 1
	}, 5*time.Second, 20*time.Millisecond)
}
