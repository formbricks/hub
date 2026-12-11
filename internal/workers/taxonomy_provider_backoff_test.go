package workers

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/service"
)

type deferredTaxonomyBatch struct{ after time.Duration }

func (p deferredTaxonomyBatch) ProcessBatch(context.Context, string, uuid.UUID) (bool, error) {
	return false, &service.TaxonomyComputeRetryError{After: p.after}
}

type unexpectedTaxonomyDispatch struct{ t *testing.T }

func (d unexpectedTaxonomyDispatch) DispatchTenant(context.Context, string) (int, error) {
	d.t.Error("an unfinished provider checkpoint must not admit another job")

	return 0, nil
}

func TestTaxonomyWorkerSnoozesProviderRecoveryWithoutQueueFailureAttempts(t *testing.T) {
	for _, after := range []time.Duration{30 * time.Second, 480 * time.Second} {
		worker := NewTaxonomyClassificationWorker(deferredTaxonomyBatch{after}, unexpectedTaxonomyDispatch{t})
		err := worker.Work(t.Context(), &river.Job[service.TaxonomyClassificationArgs]{
			Args: service.TaxonomyClassificationArgs{
				TenantID: "dataset",
				JobID:    uuid.New(),
			},
		})

		var snooze *river.JobSnoozeError
		require.ErrorAs(t, err, &snooze)
		require.Equal(t, after, snooze.Duration)
	}
}
