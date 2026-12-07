package service

import (
	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

const (
	// TaxonomyClassificationQueueName isolates bounded classification from ingestion and webhooks.
	TaxonomyClassificationQueueName = "taxonomy_classification"
	// TaxonomyDispatchQueueName carries metadata-only recovery sweeps.
	TaxonomyDispatchQueueName  = "taxonomy_dispatch"
	taxonomySchedulingAttempts = 5
)

// TaxonomyClassificationArgs contains identity only; the worker rechecks every source and tenant.
type TaxonomyClassificationArgs struct {
	TenantID string    `json:"tenant_id" river:"unique"`
	JobID    uuid.UUID `json:"job_id"    river:"unique"`
}

// Kind identifies the bounded batch worker.
func (TaxonomyClassificationArgs) Kind() string { return "taxonomy_classification" }

// InsertOpts coalesces in-flight scheduling while allowing recovery after a terminal River attempt.
func (TaxonomyClassificationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue: TaxonomyClassificationQueueName, MaxAttempts: taxonomySchedulingAttempts,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: InFlightUniqueStates()},
	}
}

// TaxonomyDispatchArgs recovers durable pending work; it contains no tenant content or snapshots.
type TaxonomyDispatchArgs struct{}

// Kind identifies the recovery sweep.
func (TaxonomyDispatchArgs) Kind() string { return "taxonomy_dispatch" }

// InsertOpts prevents overlapping periodic sweeps.
func (TaxonomyDispatchArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue: TaxonomyDispatchQueueName, MaxAttempts: taxonomySchedulingAttempts,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: InFlightUniqueStates()},
	}
}
