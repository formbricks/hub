package repository

import (
	"context"
	"fmt"
)

// CountExcludedTaxonomyOriginals explains eligibility before any job or tree exists. No text is returned.
func (r *TaxonomyRepository) CountExcludedTaxonomyOriginals(ctx context.Context, tenantID string) (int, error) {
	// Display-only counts may lag ingestion by 30 seconds. Admission always freezes fresh SQL counts.
	if r.excludedCounts != nil {
		if count, found := r.excludedCounts.Get(tenantID); found {
			return count, nil
		}
	}

	var count int

	err := r.db.QueryRow(ctx, `SELECT count(*) FROM feedback_records fr WHERE tenant_id=$1 AND `+taxonomyEligibleOriginalTextSQL+` IS NULL`,
		tenantID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count excluded original answers: %w", err)
	}

	if r.excludedCounts != nil {
		r.excludedCounts.Add(tenantID, count)
	}

	return count, nil
}
