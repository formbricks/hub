package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
	"github.com/formbricks/hub/internal/workers"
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
	bundle := river.NewWorkers()
	river.AddWorker(bundle, workers.NewTaxonomyClassificationWorker(service.NewTaxonomyClassificationJobs(fixture.jobs, client)))
	queue, err := river.NewClient(riverpgxv5.New(fixture.harness.db), &river.Config{
		Workers: bundle, Queues: map[string]river.QueueConfig{service.TaxonomyClassificationQueueName: {MaxWorkers: 1}},
		FetchPollInterval: 100 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, cleanupErr := fixture.harness.db.Exec(ctx, `DELETE FROM river_job WHERE kind='taxonomy_classification'
 AND args->>'tenant_id'=$1`, fixture.tenant)
		require.NoError(t, cleanupErr)
	})

	dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
	inserted, err := dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, inserted, "a committed Refresh survives without any API-process callback")
	inserted, err = dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Equal(t, 0, inserted, "repeated recovery coalesces in-flight queue entries")
	require.NoError(t, queue.Start(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		require.NoError(t, queue.StopAndCancel(ctx))
	})
	require.Eventually(t, func() bool {
		status, readErr := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)

		return readErr == nil && status.State == "completed"
	}, 10*time.Second, 20*time.Millisecond)
	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, assignments.Assignments, 1)
	require.Equal(t, fixture.tree.leafID, assignments.Assignments[0].TopicID)
}

var _ service.RiverBatchInserter = (*river.Client[pgx.Tx])(nil)
