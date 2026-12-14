package workers

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTaxonomyEmbeddingDenialsBackOffButApprovalsStayFresh(t *testing.T) {
	now := time.Unix(1000, 0)
	allowed, calls := false, 0

	policy := &taxonomyEmbeddingPolicy{
		now: func() time.Time { return now }, denied: make(map[string]taxonomyPolicyDenial),
		read: func(context.Context, string) (bool, error) {
			calls++

			return allowed, nil
		},
	}
	for _, expected := range []time.Duration{
		30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 8 * time.Minute,
	} {
		require.Equal(t, expected, policy.pause(t.Context(), "tenant-a"))

		before := calls

		require.Equal(t, expected, policy.pause(t.Context(), "tenant-a"))
		require.Equal(t, before, calls)

		now = now.Add(expected)
	}

	allowed = true

	require.Zero(t, policy.pause(t.Context(), "tenant-a"))

	before := calls

	require.Zero(t, policy.pause(t.Context(), "tenant-a"))
	require.Equal(t, before+1, calls, "an approval is never reused")

	allowed = false

	require.Equal(t, 30*time.Second, policy.pause(t.Context(), "tenant-a"))

	before = calls

	require.Equal(t, 30*time.Second, policy.pause(t.Context(), "tenant-b"))
	require.Equal(t, before+1, calls, "a denial never crosses tenants")

	for i := range taxonomyPolicyDenialLimit + 1 {
		policy.pause(t.Context(), strconv.Itoa(i))
	}

	require.Len(t, policy.denied, taxonomyPolicyDenialLimit, "queue depth must not create an unbounded tenant cache")
}

func TestTaxonomyEmbeddingConcurrentDenialsShareOnePolicyRequest(t *testing.T) {
	var calls atomic.Int32

	started, release := make(chan struct{}), make(chan struct{})
	policy := &taxonomyEmbeddingPolicy{
		now: time.Now, denied: make(map[string]taxonomyPolicyDenial),
		read: func(context.Context, string) (bool, error) {
			calls.Add(1)
			close(started)
			<-release

			return false, nil
		},
	}

	done := make(chan time.Duration, 32)
	go func() { done <- policy.pause(t.Context(), "tenant") }()

	<-started

	for range 31 {
		go func() { done <- policy.pause(t.Context(), "tenant") }()
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Positive(t, policy.pause(ctx, "tenant"), "a cancelled waiter yields without authorizing a call")
	close(release)

	for range 32 {
		require.Positive(t, <-done)
	}

	require.EqualValues(t, 1, calls.Load())
}
