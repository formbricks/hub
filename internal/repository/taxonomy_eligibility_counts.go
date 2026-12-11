package repository

import (
	"context"
	"fmt"
)

// CountExcludedTaxonomyOriginals explains eligibility before any job or tree exists. No text is returned.
func (r *TaxonomyRepository) CountExcludedTaxonomyOriginals(ctx context.Context, tenantID string) (int, error) {
	var count int

	err := r.db.QueryRow(ctx, `SELECT count(*) FROM feedback_records fr WHERE tenant_id=$1 AND `+taxonomyEligibleOriginalTextSQL+` IS NULL`,
		tenantID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count excluded original answers: %w", err)
	}

	return count, nil
}
