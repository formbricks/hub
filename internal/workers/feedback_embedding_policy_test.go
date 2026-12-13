package workers

import (
	"context"
	"errors"
	"testing"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

func TestTaxonomyEmbeddingChecksCurrentOrganizationPolicyBeforeProvider(t *testing.T) {
	for _, scenario := range []string{"missing", "disabled", "unavailable", "enabled"} {
		t.Run(scenario, func(t *testing.T) {
			svc := &mockEmbeddingService{record: translatedTextRecord("Original answer", "Translated answer")}
			client := &mockEmbeddingClient{embedding: []float32{0.1}}

			worker := NewFeedbackEmbeddingWorker(svc, client, "", nil)
			if scenario != "missing" {
				worker.SetTaxonomyOrganizationPolicy(func(_ context.Context, tenant string) (bool, error) {
					require.Equal(t, svc.record.TenantID, tenant)

					if scenario == "unavailable" {
						return false, errors.New("policy unavailable")
					}

					return scenario == "enabled", nil
				})
			}

			err := worker.Work(t.Context(), taxonomyEmbeddingJob(1))
			if scenario == "enabled" {
				require.NoError(t, err)
				require.NotEmpty(t, client.input)
			} else {
				var snooze *river.JobSnoozeError
				require.ErrorAs(t, err, &snooze)
				require.Empty(t, client.input)
			}
		})
	}
}

func TestTaxonomyEmbeddingCoalescesDeniedPolicyAcrossQueuedRecords(t *testing.T) {
	svc := &mockEmbeddingService{record: translatedTextRecord("Original answer", "Translated answer")}
	client := &mockEmbeddingClient{embedding: []float32{0.1}}
	worker := NewFeedbackEmbeddingWorker(svc, client, "", nil)
	calls := 0

	worker.SetTaxonomyOrganizationPolicy(func(context.Context, string) (bool, error) {
		calls++

		return false, nil
	})

	for range 100 {
		var snooze *river.JobSnoozeError
		require.ErrorAs(t, worker.Work(t.Context(), taxonomyEmbeddingJob(1)), &snooze)
	}

	require.Equal(t, 1, calls, "a disabled tenant's queue must not amplify callback traffic")
	require.Empty(t, client.input)
}
