package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func readClassificationJobRequest(ctx context.Context, transaction tenantWriteTx, tenantID string, requestID uuid.UUID,
	requestHash string,
) (*models.TaxonomyJob, error) {
	var (
		jobID  uuid.UUID
		stored string
	)
	if err := transaction.QueryRow(ctx, `SELECT job_id,request_hash FROM taxonomy_classification_requests
  WHERE tenant_id=$1 AND request_id=$2`, tenantID, requestID).Scan(&jobID, &stored); err != nil {
		return nil, fmt.Errorf("read taxonomy request receipt: %w", err)
	}

	if stored != requestHash {
		return nil, huberrors.NewConflictError("the request ID belongs to a different taxonomy job request")
	}

	return scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND id=$2`, tenantID, jobID))
}

// The caller holds the dataset scope lock, so concurrent coalescing cannot bypass this limit.
func recordClassificationJobRequest(ctx context.Context, transaction tenantWriteTx, receipt taxonomyJobRequestReceipt,
) error {
	var count int
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM taxonomy_classification_requests WHERE tenant_id=$1 AND job_id=$2`,
		receipt.tenantID, receipt.jobID).Scan(&count); err != nil {
		return fmt.Errorf("count taxonomy job retry receipts: %w", err)
	}

	if count >= models.TaxonomyJobMaxRequestReceipts {
		return huberrors.NewValidationError("mutation_id",
			fmt.Sprintf("a taxonomy job accepts at most %d distinct request IDs; reuse the request ID for retries",
				models.TaxonomyJobMaxRequestReceipts))
	}

	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_classification_requests
 (tenant_id,request_id,job_id,request_hash,actor_id,operation)
  VALUES($1,$2,$3,$4,$5,$6)`, receipt.tenantID, receipt.requestID, receipt.jobID,
		receipt.requestHash, receipt.actorID, receipt.operation); err != nil {
		return fmt.Errorf("store taxonomy job retry receipt: %w", err)
	}

	return nil
}

type taxonomyJobRequestReceipt struct {
	tenantID                        string
	requestID, jobID                uuid.UUID
	requestHash, actorID, operation string
}
