package tests

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTaxonomyCancellationCheckpointsAndSettlesBothComputePhases(t *testing.T) {
	for _, phase := range []string{"discovery", "classification"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "cancelled-checkpoint", 3)
			if phase == "classification" {
				finishDiscoveryWithoutAdditions(t, fixture)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			client := classificationHTTPClient(t, http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				_, _ = io.Copy(io.Discard, request.Body)

				cancel()
				<-request.Context().Done()
			}))
			_, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)

			var leases int
			require.NoError(t, fixture.harness.db.QueryRow(t.Context(),
				`SELECT count(*) FROM taxonomy_classification_leases WHERE tenant_id=$1`,
				fixture.tenant).Scan(&leases))
			require.Zero(t, leases, "cancellation must settle now, without waiting for expiry")
			job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Less(t, job.Budget.TotalActiveComputeMilliseconds,
				int64(180000), "returned cancellation records elapsed time, not an abandoned lease charge")
		})
	}
}
