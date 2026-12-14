package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

// Reserve only after reading nonempty work. Empty finalization never spends an admission.
func reserveTaxonomyComputeBatch(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	token uuid.UUID,
) (bool, error) {
	if err := requireTaxonomyBatchLease(ctx, transaction, job, token); err != nil {
		return false, err
	}

	reserved, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs
 SET budget_compute_batches=budget_compute_batches+1,total_compute_batches=total_compute_batches+1,updated_at=NOW()
 WHERE tenant_id=$1 AND id=$2 AND budget_compute_batches<budget_compute_batch_limit
 AND budget_active_milliseconds<budget_active_milliseconds_limit`, job.TenantID, job.ID)
	if err != nil {
		return false, fmt.Errorf("reserve taxonomy compute budget: %w", err)
	}

	if reserved.RowsAffected() != 1 {
		return false, setClassificationJobTerminal(ctx, transaction, job, "incomplete", "processing_budget")
	}

	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_leases SET compute_admitted_at=clock_timestamp()
 WHERE tenant_id=$1 AND job_id=$2 AND token=$3`, job.TenantID, job.ID, token); err != nil {
		return false, fmt.Errorf("mark taxonomy compute admission: %w", err)
	}

	return true, nil
}

type taxonomyLeaseSettlement struct {
	tenantID                  string
	jobID, token              uuid.UUID
	expiredOnly, conservative bool
}

// Delete and charge in one statement, so every admitted token is settled at most once.
// Only expired-lease recovery intentionally selects any job for this explicitly locked tenant.
func settleTaxonomyComputeLease(ctx context.Context, transaction tenantWriteTx, scope taxonomyLeaseSettlement) error {
	if _, err := transaction.Exec(ctx, `WITH retired AS (
 DELETE FROM taxonomy_classification_leases WHERE tenant_id=$1
 AND ($2::uuid='00000000-0000-0000-0000-000000000000'::uuid OR job_id=$2)
 AND ($3::uuid='00000000-0000-0000-0000-000000000000'::uuid OR token=$3)
 AND (NOT $4::boolean OR expires_at<=clock_timestamp()) RETURNING tenant_id,job_id,compute_admitted_at
 ), charged AS (
 SELECT tenant_id,job_id,CASE WHEN compute_admitted_at IS NULL THEN 0 WHEN $5::boolean THEN 180000
 ELSE LEAST(180000,GREATEST(1,CEIL(EXTRACT(EPOCH FROM clock_timestamp()-compute_admitted_at)*1000)))::bigint END AS milliseconds
 FROM retired
 ) UPDATE taxonomy_classification_jobs job SET
 budget_active_milliseconds=job.budget_active_milliseconds+charged.milliseconds,
 total_active_milliseconds=job.total_active_milliseconds+charged.milliseconds
 FROM charged WHERE job.tenant_id=charged.tenant_id AND job.id=charged.job_id`, scope.tenantID, scope.jobID, scope.token,
		scope.expiredOnly, scope.conservative); err != nil {
		return fmt.Errorf("settle taxonomy compute lease: %w", err)
	}

	return nil
}
