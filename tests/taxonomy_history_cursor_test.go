package tests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyHistoryChunksKeepOneSnapshotAcrossConcurrentArrivalsAndEdits(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "history-cursor")

	var last uuid.UUID
	for range 1025 {
		last = insertIncomingRecord(t, fixture)
	}

	_, err := fixture.harness.db.Exec(t.Context(), `CREATE FUNCTION taxonomy_test_history_gate() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_advisory_xact_lock(hashtextextended('taxonomy_history_test|'||NEW.tenant_id,0)); RETURN NEW; END $$;
 CREATE TRIGGER taxonomy_test_history_gate BEFORE INSERT ON taxonomy_classification_inputs
 FOR EACH ROW EXECUTE FUNCTION taxonomy_test_history_gate()`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, cleanupErr := fixture.harness.db.Exec(context.Background(), `DROP TRIGGER taxonomy_test_history_gate ON taxonomy_classification_inputs;
 DROP FUNCTION taxonomy_test_history_gate()`)
		require.NoError(t, cleanupErr)
	})
	blocker, err := fixture.harness.db.Acquire(t.Context())
	require.NoError(t, err)

	defer blocker.Release()

	key := "taxonomy_history_test|" + fixture.tenant
	_, err = blocker.Exec(t.Context(), `SELECT pg_advisory_lock(hashtextextended($1,0))`, key)
	require.NoError(t, err)

	defer func() {
		_, _ = blocker.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1,0))`, key)
	}()

	var pid int
	require.NoError(t, blocker.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid))

	type admission struct {
		job *models.TaxonomyJob
		err error
	}

	result := make(chan admission, 1)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	go func() {
		job, err := fixture.jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
			TenantID: fixture.tenant, TreeID: fixture.tree.rootID, ExpectedRevision: 1, ActorID: "manager", MutationID: uuid.New(),
		})
		result <- admission{job, err}
	}()

	require.Eventually(t, func() bool {
		var waiting bool

		e := fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting)

		return e == nil && waiting
	}, 2*time.Second, 10*time.Millisecond)
	later := insertIncomingRecord(t, fixture)
	_, err = fixture.harness.db.Exec(ctx, `UPDATE feedback_records SET value_text='An edit after the frozen snapshot'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, last)
	require.NoError(t, err)
	_, err = blocker.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1,0))`, key)
	require.NoError(t, err)

	outcome := <-result
	require.NoError(t, outcome.err)
	require.EqualValues(t, 1025, outcome.job.RecordCount, "every chunk belongs to the original cursor snapshot")

	var arrived bool
	require.NoError(t, fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_classification_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=$3)`, fixture.tenant, outcome.job.ID, later).Scan(&arrived))
	require.False(t, arrived)

	var hash string
	require.NoError(t, fixture.harness.db.QueryRow(ctx, `SELECT source_hash FROM taxonomy_classification_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=$3`, fixture.tenant, outcome.job.ID, last).Scan(&hash))

	expected := sha256.Sum256([]byte("Login was confusing"))
	require.Equal(t, hex.EncodeToString(expected[:]), hash, "a later fetch cannot adopt an edit committed after the snapshot")
}
