package tests

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyRefreshRecoversIntoRealRiverWorker(t *testing.T) {
	fixture := newClassificationJobFixture(t, "river-recovery")
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	queue := newTaxonomyWorkerQueue(t, fixture, client)

	dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
	inserted, err := dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, inserted, "a committed Refresh survives without any API-process callback")
	inserted, err = dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Equal(t, 0, inserted, "repeated recovery coalesces in-flight queue entries")
	startTaxonomyQueue(t, queue)

	require.Eventually(t, func() bool {
		status, readErr := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)

		return readErr == nil && status.State == "completed"
	}, 10*time.Second, 20*time.Millisecond)
	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, assignments.Assignments, 1)
	require.Equal(t, fixture.tree.leafID, assignments.Assignments[0].TopicID)
}

func TestTaxonomyIncomingRecoversReceiptsIntoRealRiverWorker(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-river")
	record := insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	setTaxonomyAutomation(t, fixture, true)

	client, dispatched := observedClassificationClient(t, fixture)
	queue := newTaxonomyWorkerQueue(t, fixture, client)

	dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
	inserted, err := dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, inserted, "the sweep admits durable source receipts without an ingestion-process callback")
	startTaxonomyQueue(t, queue)

	require.Eventually(t, func() bool {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)

		return readErr == nil && len(assignments.Assignments) == 1
	}, 10*time.Second, 20*time.Millisecond)
	input := nextDispatchedClassification(t, dispatched)
	jobID, err := uuid.Parse(input.JobID)
	require.NoError(t, err)
	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, jobID)
	require.NoError(t, err)
	require.Equal(t, "incoming", job.Kind)
	require.Equal(t, "completed", job.State)
}

var _ service.RiverBatchInserter = (*river.Client[pgx.Tx])(nil)
