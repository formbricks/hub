package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTaxonomyProviderRecoveryBackoffIsBoundedAndExponential(t *testing.T) {
	for index, want := range []int{30, 60, 120, 240, 480} {
		require.Equal(t, time.Duration(want)*time.Second, newTaxonomyComputeRetryError(index+1).After)
	}

	require.Equal(t, 30*time.Second, newTaxonomyComputeRetryError(0).After)
	require.Equal(t, 480*time.Second, newTaxonomyComputeRetryError(1000).After)
}
