package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func TestBoundedRetryDeferralCannotPreventTheNextAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dispatcher := &TaxonomyClassificationDispatcher{}
	deferredContext := make(chan context.Context, 1)
	finished := make(chan bool, 1)

	go func() {
		dispatcher.prepareAutomatic(ctx, "blocked", taxonomyAutomaticAdmission{
			kind: "incoming",
			prepare: func(context.Context, string) (*models.TaxonomyJob, error) {
				failure := huberrors.NewTaxonomyAdmissionError(uuid.New(), errors.New("snapshot unavailable"))
				failure.Generation = 7

				return nil, failure
			},
			deferRetry: func(retryCtx context.Context, _ string, _ uuid.UUID, generation int64) (time.Time, error) {
				assert.EqualValues(t, 7, generation)

				deferredContext <- retryCtx

				<-retryCtx.Done() // A retry transaction blocked on the real dataset lock has this boundary.

				return time.Time{}, retryCtx.Err()
			},
		})

		healthy := false

		dispatcher.prepareAutomatic(ctx, "healthy", taxonomyAutomaticAdmission{
			kind: "incoming",
			prepare: func(admissionCtx context.Context, _ string) (*models.TaxonomyJob, error) {
				healthy = admissionCtx.Err() == nil

				return &models.TaxonomyJob{}, nil
			},
		})

		finished <- healthy
	}()

	retryCtx := <-deferredContext
	retryDeadline, bounded := retryCtx.Deadline()
	parentDeadline, parentBounded := ctx.Deadline()
	isolated := bounded && (!parentBounded || retryDeadline.Before(parentDeadline))
	assert.True(t, isolated, "retry-state deferral must have its own shorter deadline")

	if !isolated {
		cancel() // Release the pre-fix callback; cancellation must not masquerade as successful isolation.
	}

	select {
	case healthy := <-finished:
		require.True(t, healthy, "the following dataset must be admitted while the sweep context remains live")
	case <-time.After(3 * time.Second):
		t.Fatal("the retry callback exceeded its bounded context")
	}
}

func TestWeeklyAdmissionDeadlineStillPersistsBoundedRetryDeferral(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	run := uuid.New()
	called := false
	dispatcher := &TaxonomyClassificationDispatcher{}
	dispatcher.prepareAutomatic(ctx, "tenant", taxonomyAutomaticAdmission{
		kind: "weekly",
		prepare: func(context.Context, string) (*models.TaxonomyJob, error) {
			cancel()

			return nil, huberrors.NewTaxonomyAdmissionError(run, context.DeadlineExceeded)
		},
		deferRetry: func(retryCtx context.Context, tenant string, observed uuid.UUID, _ int64) (time.Time, error) {
			called = true

			require.NoError(t, retryCtx.Err(), "the expired sweep must not cancel retry persistence")
			require.Equal(t, "tenant", tenant)
			require.Equal(t, run, observed)

			deadline, ok := retryCtx.Deadline()
			require.True(t, ok)
			require.LessOrEqual(t, time.Until(deadline), time.Second)

			return time.Now().Add(time.Minute), nil
		},
	})
	require.True(t, called)
}
