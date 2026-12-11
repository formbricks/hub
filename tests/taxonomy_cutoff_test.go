package tests

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyCutoffIdentifiesTheManifestStatementBeforeLaterArrivals(t *testing.T) {
	for _, kind := range []string{"refresh", "incoming"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newLiveClassificationFixture(t, "cutoff-"+kind)
			setTaxonomyAutomation(t, fixture, true)
			insertIncomingRecord(t, fixture)

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			blocker, err := fixture.harness.db.Begin(ctx)
			require.NoError(t, err)

			defer func() { _ = blocker.Rollback(context.WithoutCancel(ctx)) }()

			name := "cutoff_" + uuid.New().String()[:8]
			_, err = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, name)
			require.NoError(t, err)

			var blockerPID int
			require.NoError(t, blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID))

			_, err = fixture.harness.db.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF NEW.tenant_id='%s' THEN PERFORM pg_advisory_xact_lock(hashtextextended('%s',0)); END IF;
 RETURN NEW; END $$; CREATE TRIGGER %s AFTER INSERT ON taxonomy_classification_inputs
 FOR EACH ROW EXECUTE FUNCTION %s();`, name, fixture.tenant, name, name, name))
			require.NoError(t, err)
			t.Cleanup(func() {
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cleanupCancel()

				_, cleanupErr := fixture.harness.db.Exec(cleanupCtx, fmt.Sprintf(
					`DROP TRIGGER IF EXISTS %s ON taxonomy_classification_inputs; DROP FUNCTION IF EXISTS %s();`, name, name))
				require.NoError(t, cleanupErr)
			})

			type outcome struct {
				job *models.TaxonomyJob
				err error
			}

			result := make(chan outcome, 1)

			go func() {
				var (
					job          *models.TaxonomyJob
					admissionErr error
				)
				if kind == "incoming" {
					job, admissionErr = fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
				} else {
					job, admissionErr = fixture.jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
						TenantID: fixture.tenant, ActorID: "analyst", ExpectedRevision: 1,
						MutationID: uuid.New(), TreeID: fixture.tree.rootID,
					})
				}

				result <- outcome{job, admissionErr}
			}()

			require.Eventually(t, func() bool {
				var waiting bool

				queryErr := fixture.harness.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE $1=ANY(pg_blocking_pids(pid)) AND wait_event_type='Lock')`, blockerPID).Scan(&waiting)

				return queryErr == nil && waiting
			}, 3*time.Second, 10*time.Millisecond)

			var laterBoundary time.Time
			require.NoError(t, fixture.harness.db.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&laterBoundary))
			insertIncomingRecord(t, fixture)
			require.NoError(t, blocker.Commit(ctx))

			admitted := <-result
			require.NoError(t, admitted.err)
			require.NotNil(t, admitted.job)
			require.EqualValues(t, 1, admitted.job.RecordCount)
			require.True(t, admitted.job.Cutoff.Before(laterBoundary), "cutoff must identify the manifest statement, not its later completion")
		})
	}
}
