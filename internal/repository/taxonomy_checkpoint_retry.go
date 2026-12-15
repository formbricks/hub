package repository

import (
	"context"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

// A fenced, returned transient failure keeps its semantic attempt available. Compute admissions
// remain charged. Backoff counts consecutive unavailable batches independently of semantic retries.
func checkpointTaxonomyProviderRetry(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob, transient bool) error {
	_, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs SET provider_retry_count=
 CASE WHEN $3 THEN LEAST(provider_retry_count+1,5) ELSE 0 END WHERE tenant_id=$1 AND id=$2`, job.TenantID, job.ID, transient)
	if err != nil {
		return fmt.Errorf("checkpoint provider recovery: %w", err)
	}

	return nil
}

func finishPermanentTaxonomyProviderFailure(ctx context.Context, transaction tenantWriteTx,
	job *models.TaxonomyJob, reason string,
) error {
	progress, err := readClassificationProgress(ctx, transaction, job)
	if err != nil {
		return err
	}

	if err := saveClassificationProgress(ctx, transaction, job, progress, true); err != nil {
		return err
	}

	return setClassificationJobTerminal(ctx, transaction, job, "unsupported", reason)
}
