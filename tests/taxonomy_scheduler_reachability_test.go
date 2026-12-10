package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyRunnableInventorySkipsAFullPageAlreadyInRiver(t *testing.T) {
	healthy := newClassificationJobFixture(t, "unscheduled-after-full-page")
	db := healthy.harness.db
	prefix := seedIncomingInventoryDatasets(t, db, models.TaxonomyDispatchLimit)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := db.Exec(ctx, `DELETE FROM river_job
 WHERE kind='taxonomy_classification' AND args->>'tenant_id' LIKE $1`, prefix+"%")
		require.NoError(t, err)
	})
	_, err := db.Exec(t.Context(), `WITH roots AS (
 INSERT INTO taxonomy_nodes(run_id,node_type,label,original_label,level,sort_order)
 SELECT id,'root','Root','Root',0,0 FROM taxonomy_runs WHERE tenant_id LIKE $1 RETURNING id,run_id
 ) INSERT INTO taxonomy_classification_jobs(tenant_id,run_id,tree_id,tree_revision,tree_hash,kind,actor_id,
 configuration_revision,graph_revision,context_document,updated_at)
 SELECT run.tenant_id,run.id,root.id,run.curation_revision,taxonomy_classification_tree_hash(run.id),
 'refresh','fixture',0,0,'{}','2000-01-01'
 FROM roots root JOIN taxonomy_runs run ON run.id=root.run_id`, prefix+"%")
	require.NoError(t, err)
	rows, err := db.Query(t.Context(), `SELECT tenant_id,id FROM taxonomy_classification_jobs WHERE tenant_id LIKE $1`, prefix+"%")
	require.NoError(t, err)

	params := make([]river.InsertManyParams, 0, models.TaxonomyDispatchLimit)

	for rows.Next() {
		var (
			tenant string
			id     uuid.UUID
		)
		require.NoError(t, rows.Scan(&tenant, &id))
		args := service.TaxonomyClassificationArgs{TenantID: tenant, JobID: id}
		opts := args.InsertOpts()
		params = append(params, river.InsertManyParams{Args: args, InsertOpts: &opts})
	}

	require.NoError(t, rows.Err())
	rows.Close()
	require.Len(t, params, models.TaxonomyDispatchLimit)
	queue := newTaxonomyQueue(t, healthy, &river.Config{})
	_, err = queue.InsertMany(t.Context(), params)
	require.NoError(t, err)
	jobs, err := healthy.jobs.ListRunnableClassificationJobs(t.Context())
	require.NoError(t, err)
	require.Contains(t, jobs, models.TaxonomyRunnableJob{TenantID: healthy.tenant, ID: healthy.job.ID},
		"an older duplicate-only page cannot suppress an unscheduled committed job")
	_, err = queue.Insert(t.Context(), service.TaxonomyClassificationArgs{TenantID: healthy.tenant, JobID: healthy.job.ID}, nil)
	require.NoError(t, err)
	jobs, err = healthy.jobs.ListRunnableClassificationJobs(t.Context())
	require.NoError(t, err)
	require.Empty(t, jobs)
}

func TestTaxonomySweepRecoversCommittedWorkBeforeBlockedAdmission(t *testing.T) {
	bad := newLiveClassificationFixture(t, "blocked-admission")
	setTaxonomyAutomation(t, bad, true)
	record := insertIncomingRecord(t, bad)
	healthy := newClassificationJobFixture(t, "recover-before-admission")
	queue := newTaxonomyQueue(t, healthy, &river.Config{})

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	blocked, err := bad.harness.db.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = blocked.Rollback(context.WithoutCancel(ctx)) }()

	var pid int
	require.NoError(t, blocked.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	_, err = blocked.Exec(ctx, `SELECT id FROM feedback_records WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, bad.tenant, record)
	require.NoError(t, err)

	finished := make(chan error, 1)

	go func() {
		_, sweepErr := service.NewTaxonomyClassificationDispatcher(healthy.jobs, queue).Sweep(ctx)
		finished <- sweepErr
	}()

	require.Eventually(t, func() bool {
		var waiting bool

		readErr := bad.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting)

		return readErr == nil && waiting
	}, time.Second, 10*time.Millisecond)

	var scheduled int
	require.NoError(t, healthy.harness.db.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind='taxonomy_classification'
 AND args->>'tenant_id'=$1 AND args->>'job_id'=$2`, healthy.tenant, healthy.job.ID.String()).Scan(&scheduled))
	assert.Equal(t, 1, scheduled, "committed work must already be scheduled while another dataset admission is blocked")
	require.NoError(t, blocked.Rollback(ctx))

	select {
	case err = <-finished:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("sweep did not finish after releasing the original")
	}
}
