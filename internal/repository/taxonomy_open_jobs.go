package repository

import (
	"context"

	"github.com/formbricks/hub/internal/models"
)

// Inventories exclude unchanged paused work without letting it occupy the oldest 500 slots.
// New arrivals outside the frozen manifest do not grant another window. The receiving admission
// transaction still reviews the complete snapshot before replacing obsolete work.
const taxonomyPausedJobSnapshotUnchanged = `job.run_id=active.run_id
 AND job.tree_revision=(SELECT curation_revision FROM taxonomy_runs WHERE id=active.run_id AND tenant_id=active.tenant_id)
 AND job.configuration_revision=COALESCE((SELECT configuration_revision FROM taxonomy_applied_contexts
 WHERE tenant_id=job.tenant_id),0)
 AND ` + taxonomyJobSourceVersionsMatch

func readOpenTaxonomyJob(ctx context.Context, transaction tenantWriteTx, tenantID, kind string) (*models.TaxonomyJob, error) {
	return scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+`
 WHERE tenant_id=$1 AND kind=$2 AND (state IN ('queued','running') OR (state='incomplete' AND reason='processing_budget'))
 FOR UPDATE`, tenantID, kind))
}
