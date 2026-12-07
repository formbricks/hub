package repository

import (
	"context"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

// ListRunnableClassificationJobs is the operator scheduler's bounded, metadata-only inventory.
// It never returns source text, documents or assignments; each dispatched worker must re-check
// its receiving tenant through ClaimClassificationBatch before accessing those resources.
func (r *TaxonomyJobsRepository) ListRunnableClassificationJobs(ctx context.Context) ([]models.TaxonomyRunnableJob, error) {
	rows, err := r.db.Query(ctx, `SELECT tenant_id,id FROM taxonomy_classification_jobs
 WHERE state IN ('queued','running') ORDER BY updated_at,id LIMIT 500`)
	if err != nil {
		return nil, fmt.Errorf("list pending taxonomy job identities: %w", err)
	}
	defer rows.Close()

	jobs := make([]models.TaxonomyRunnableJob, 0)

	for rows.Next() {
		var job models.TaxonomyRunnableJob
		if err := rows.Scan(&job.TenantID, &job.ID); err != nil {
			return nil, fmt.Errorf("scan pending taxonomy job identity: %w", err)
		}

		jobs = append(jobs, job)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending taxonomy job identities: %w", err)
	}

	return jobs, nil
}
