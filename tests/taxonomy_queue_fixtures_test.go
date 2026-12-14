package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/service"
	"github.com/formbricks/hub/internal/workers"
)

func seedIncomingInventoryDatasets(t *testing.T, db *pgxpool.Pool, count int) string {
	t.Helper()

	prefix := "incoming-inventory-" + uuid.NewString() + "-"

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		for _, table := range []string{"taxonomy_runs", "feedback_records", "tenant_settings"} {
			_, err := db.Exec(ctx, `DELETE FROM `+table+` WHERE tenant_id LIKE $1`, prefix+"%")
			require.NoError(t, err)
		}
	})
	_, err := db.Exec(t.Context(), `WITH tenants AS MATERIALIZED(
 SELECT $1::text||lpad(i::text,4,'0') AS tenant_id FROM generate_series(1,$2) i
 ), runs AS(
 INSERT INTO taxonomy_runs(tenant_id,scope_type,source_type,source_id,field_id,status)
 SELECT tenant_id,'directory','','','','succeeded' FROM tenants RETURNING id,tenant_id
 ), active AS(
 INSERT INTO taxonomy_active_runs(tenant_id,scope_type,source_type,source_id,field_id,run_id)
 SELECT tenant_id,'directory','','','',id FROM runs
 ), settings AS(
 INSERT INTO tenant_settings(tenant_id,settings)
 SELECT tenant_id,'{"taxonomy_automation_enabled":true}'::jsonb FROM tenants
 ) INSERT INTO feedback_records(tenant_id,source_type,field_id,field_type,value_text,submission_id)
 SELECT tenant_id,'api','feedback','text','Login was confusing',tenant_id FROM tenants`,
		prefix, count)
	require.NoError(t, err)

	return prefix
}

func newTaxonomyQueue(t *testing.T, fixture classificationJobFixture, config *river.Config) *river.Client[pgx.Tx] {
	t.Helper()

	queue, err := river.NewClient(riverpgxv5.New(fixture.harness.db), config)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, cleanupErr := fixture.harness.db.Exec(ctx, `DELETE FROM river_job
 WHERE kind='taxonomy_classification' AND args->>'tenant_id'=$1`, fixture.tenant)
		require.NoError(t, cleanupErr)
	})

	return queue
}

func newTaxonomyWorkerQueue(t *testing.T, fixture classificationJobFixture, client *service.TaxonomyClient) *river.Client[pgx.Tx] {
	t.Helper()

	bundle := river.NewWorkers()
	dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, nil)
	river.AddWorker(bundle, workers.NewTaxonomyClassificationWorker(newTaxonomyTestJobs(fixture.jobs, client), dispatcher))

	queueName := "taxonomy_test_" + uuid.NewString()
	queue := newTaxonomyQueue(t, fixture, &river.Config{
		Plugins: []rivertype.Plugin{&taxonomyTestQueue{queue: queueName}},
		Workers: bundle, Queues: map[string]river.QueueConfig{queueName: {MaxWorkers: 1}},
		FetchPollInterval: 100 * time.Millisecond,
	})
	dispatcher.SetInserter(queue)

	return queue
}

func startTaxonomyQueue(t *testing.T, queue *river.Client[pgx.Tx]) {
	t.Helper()
	require.NoError(t, queue.Start(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		require.NoError(t, queue.StopAndCancel(ctx))
	})
}

// Ordinary fixtures opt in explicitly; organization-policy boundaries supply a live policy instead.
func newTaxonomyTestJobs(repository service.TaxonomyClassificationJobRepository,
	compute service.TaxonomyComputeClient,
) *service.TaxonomyClassificationJobs {
	return service.NewTaxonomyClassificationJobs(repository, compute, func(context.Context, string) (bool, error) { return true, nil })
}

// Provider backoff is a successful durable checkpoint with a scheduling signal, not a lost result.
func requireTaxonomyCheckpoint(t *testing.T, err error) {
	t.Helper()

	if err == nil {
		return
	}

	var retry *service.TaxonomyComputeRetryError
	require.ErrorAs(t, err, &retry, "unexpected checkpoint failure: %v", err)
	require.GreaterOrEqual(t, retry.After, 30*time.Second)
	require.LessOrEqual(t, retry.After, 480*time.Second)
}

// Each fixture consumes only its own jobs, even when another fixture left recoverable River work.
type taxonomyTestQueue struct {
	river.MiddlewareDefaults

	queue string
}

func (m *taxonomyTestQueue) InsertMany(ctx context.Context,
	params []*rivertype.JobInsertParams, next func(context.Context) ([]*rivertype.JobInsertResult,
		error),
) ([]*rivertype.JobInsertResult, error) {
	for _, param := range params {
		param.Queue = m.queue
	}

	return next(ctx)
}
