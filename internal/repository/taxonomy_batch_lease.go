package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func leaseTaxonomyBatch(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob) (uuid.UUID, error) {
	if err := settleTaxonomyComputeLease(ctx, transaction, taxonomyLeaseSettlement{
		tenantID: job.TenantID, expiredOnly: true, conservative: true,
	}); err != nil {
		return uuid.Nil, err
	}

	token := uuid.New()

	leased, err := transaction.Exec(ctx, `INSERT INTO taxonomy_classification_leases(tenant_id,job_id,token,expires_at)
 VALUES($1,$2,$3,clock_timestamp()+interval '180 seconds') ON CONFLICT(tenant_id) DO UPDATE
 SET job_id=EXCLUDED.job_id,token=EXCLUDED.token,expires_at=EXCLUDED.expires_at
 WHERE taxonomy_classification_leases.expires_at <= clock_timestamp()`, job.TenantID, job.ID, token)
	if err != nil {
		return uuid.Nil, fmt.Errorf("lease taxonomy batch: %w", err)
	}

	if leased.RowsAffected() != 1 {
		return uuid.Nil, huberrors.NewConflictError("another taxonomy batch is running for this dataset")
	}

	return token, nil
}

func requireTaxonomyBatchLease(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob, token uuid.UUID) error {
	var valid bool
	if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_classification_leases
 WHERE tenant_id=$1 AND job_id=$2 AND token=$3 AND expires_at>clock_timestamp())`, job.TenantID, job.ID,
		token).Scan(&valid); err != nil {
		return fmt.Errorf("check taxonomy batch lease: %w", err)
	}

	if !valid {
		return huberrors.NewConflictError("the taxonomy batch lease expired or was replaced")
	}

	return nil
}

func releaseTaxonomyBatch(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob, token uuid.UUID) error {
	return settleTaxonomyComputeLease(ctx, transaction, taxonomyLeaseSettlement{
		tenantID: job.TenantID, jobID: job.ID, token: token,
	})
}
