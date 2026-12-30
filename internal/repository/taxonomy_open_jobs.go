package repository

import (
	"context"

	"github.com/formbricks/hub/internal/models"
)

// taxonomyJobContextUnchanged is every snapshot condition except the curated vocabulary: the
// root, the applied configuration, and the job's own staged discovery proposals.
const taxonomyJobContextUnchanged = `EXISTS(SELECT 1 FROM taxonomy_nodes WHERE id=job.tree_id AND run_id=job.run_id
 AND node_type='root' AND removed_at IS NULL)
 AND job.configuration_revision=COALESCE((SELECT configuration_revision FROM taxonomy_applied_contexts
 WHERE tenant_id=job.tenant_id),0)
 AND NOT EXISTS(SELECT 1 FROM taxonomy_discovery_candidates WHERE job_id=job.id AND tenant_id=job.tenant_id AND discarded)
 AND (job.discovery_tree_hash IS NULL OR job.discovery_tree_hash=taxonomy_discovery_tree_hash(job.id))`

// taxonomyJobMetadataSnapshotUnchanged freezes the vocabulary: any curation edit invalidates the job.
// Private trees (initial, draft, draft_catchup) use it; nobody curates them while they generate.
const taxonomyJobMetadataSnapshotUnchanged = `job.tree_revision=(SELECT curation_revision FROM taxonomy_runs
 WHERE id=job.run_id AND tenant_id=job.tenant_id)
 AND job.tree_hash=taxonomy_classification_tree_hash(job.run_id) AND ` + taxonomyJobContextUnchanged

// taxonomyLiveJobSnapshotCompatible lets live-tree work (refresh, weekly, incoming) survive curation:
// every curator edit advances curation_revision, and the job rebases onto it. A vocabulary change
// without an advanced revision is a write by an older replica that cannot bump the revision; that
// still invalidates the job, as the tree hash was introduced to do (migration 038).
const taxonomyLiveJobSnapshotCompatible = `(job.tree_revision<(SELECT curation_revision FROM taxonomy_runs
 WHERE id=job.run_id AND tenant_id=job.tenant_id)
 OR (job.tree_revision=(SELECT curation_revision FROM taxonomy_runs WHERE id=job.run_id AND tenant_id=job.tenant_id)
 AND job.tree_hash=taxonomy_classification_tree_hash(job.run_id))) AND ` + taxonomyJobContextUnchanged

// Inventories exclude unchanged paused work without letting it occupy the oldest 500 slots.
// New arrivals outside the frozen manifest do not grant another window. The receiving admission
// transaction still reviews the complete snapshot before replacing obsolete work. Paused work in
// these inventories is always live-tree work, so compatible curation does not make it obsolete.
const taxonomyPausedJobSnapshotUnchanged = `job.run_id=active.run_id AND ` +
	taxonomyLiveJobSnapshotCompatible + ` AND ` + taxonomyJobSourceVersionsMatch

func readOpenTaxonomyJob(ctx context.Context, transaction tenantWriteTx, tenantID, kind string) (*models.TaxonomyJob, error) {
	return scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+`
 WHERE tenant_id=$1 AND kind=$2 AND (state IN ('queued','running') OR (state='incomplete' AND reason='processing_budget'))
 FOR UPDATE`, tenantID, kind))
}
