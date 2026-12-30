package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/models"
)

// isLiveTreeTaxonomyJob reports whether a job classifies against the active, curated tree. Curators
// may edit that tree while the job runs; private generation trees are never curated mid-run.
func isLiveTreeTaxonomyJob(kind string) bool {
	return kind == "refresh" || kind == "weekly" || kind == "incoming"
}

// rebaseLiveTaxonomyJob moves a live-tree job onto the curated revision it has just been checked
// compatible with. Every batch reads the vocabulary afresh, so rebasing only re-arms the fence: an
// unbumped vocabulary write after this point still ends the job stale. The first rebase records the
// revision the job was admitted on. The caller holds the dataset scope lock and the job row lock,
// and run is the row it locked: every curation bump in this transaction updates
// run.CurationRevision, so an unmoved revision skips the write.
func rebaseLiveTaxonomyJob(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun,
) error {
	if job.TreeRevision >= run.CurationRevision {
		return nil // The locked run has not moved since the job's last rebase.
	}

	var revision int64

	err := transaction.QueryRow(ctx, `UPDATE taxonomy_classification_jobs job
 SET admitted_tree_revision=COALESCE(job.admitted_tree_revision,job.tree_revision),
 tree_revision=run.curation_revision,tree_hash=taxonomy_classification_tree_hash(run.id),updated_at=clock_timestamp()
 FROM taxonomy_runs run WHERE job.tenant_id=$1 AND job.id=$2 AND run.id=job.run_id AND run.tenant_id=job.tenant_id
 AND job.tree_revision<run.curation_revision
 RETURNING job.tree_revision`, job.TenantID, job.ID).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // Already on the current revision.
	}

	if err != nil {
		return fmt.Errorf("rebase taxonomy job onto curated revision: %w", err)
	}

	job.TreeRevision = revision

	return nil
}
