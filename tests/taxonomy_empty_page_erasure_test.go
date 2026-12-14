package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func TestClassificationEmptyErasedPageRemainsRetryableWithoutHoldingLease(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "empty-page-erasure", models.TaxonomyClassifyRecordLimit+3)
	finishDiscoveryWithoutAdditions(t, fixture)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	eraser, err := fixture.harness.db.Begin(ctx)

	require.NoError(t, err)
	defer func() { _ = eraser.Rollback(t.Context()) }()

	rows, err := eraser.Query(ctx, `SELECT id FROM feedback_records WHERE tenant_id=$1
 ORDER BY id LIMIT $2 FOR UPDATE`, fixture.tenant, models.TaxonomyClassifyRecordLimit)
	require.NoError(t, err)

	ids := make([]uuid.UUID, 0, models.TaxonomyClassifyRecordLimit)

	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}

	require.NoError(t, rows.Err())
	rows.Close()
	require.Len(t, ids, models.TaxonomyClassifyRecordLimit)

	var pid int
	require.NoError(t, eraser.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))

	type claimResult struct {
		batch *models.TaxonomyClassificationBatch
		err   error
	}

	claimed := make(chan claimResult, 1)

	go func() {
		batch, claimErr := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
		claimed <- claimResult{batch: batch, err: claimErr}
	}()

	require.Eventually(t, func() bool {
		var waiting bool

		err := fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)) AND wait_event_type='Lock')`, pid).Scan(&waiting)

		return err == nil && waiting
	}, 2*time.Second, 10*time.Millisecond)

	_, err = eraser.Exec(ctx, `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=ANY($2::uuid[])`, fixture.tenant, ids)
	require.NoError(t, err)
	require.NoError(t, eraser.Commit(ctx))

	outcome := <-claimed
	require.ErrorIs(t, outcome.err, huberrors.ErrConflict, "an erased page with pending survivors must remain retryable")
	require.Nil(t, outcome.batch)

	var leases int
	require.NoError(t, fixture.harness.db.QueryRow(ctx, `SELECT count(*) FROM taxonomy_classification_leases
 WHERE tenant_id=$1 AND job_id=$2`, fixture.tenant, fixture.job.ID).Scan(&leases))
	require.Zero(t, leases, "a page that admitted no compute must not monopolize the dataset")

	batch, err := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Len(t, batch.Request.Records, 3)
}
