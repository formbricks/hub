package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTaxonomySweepRetriesOnItsNextPeriodicTick(t *testing.T) {
	require.Equal(t, 1, (TaxonomyDispatchArgs{}).InsertOpts().MaxAttempts,
		"River backoff must not suppress the next level-triggered periodic sweep")
	require.Equal(t, taxonomySchedulingAttempts, (TaxonomyClassificationArgs{}).InsertOpts().MaxAttempts)
}
