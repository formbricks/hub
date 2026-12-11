package service

import "time"

const (
	taxonomyProviderRetryLevels = 5
	taxonomyCheckpointTimeout   = 30 * time.Second
)

// TaxonomyComputeRetryError means a durable checkpoint succeeded and only provider recovery is pending.
// River snoozes this outcome without spending queue failure attempts or redispatching completed peers.
type TaxonomyComputeRetryError struct{ After time.Duration }

func (e *TaxonomyComputeRetryError) Error() string { return "taxonomy provider recovery is deferred" }

func newTaxonomyComputeRetryError(attempt int) *TaxonomyComputeRetryError {
	attempt = max(1, min(attempt, taxonomyProviderRetryLevels))

	return &TaxonomyComputeRetryError{After: 30 * time.Second * time.Duration(1<<(attempt-1))}
}
