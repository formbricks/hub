package repository

import (
	"context"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

const taxonomyJobSourceVersionsMatch = `NOT EXISTS(SELECT 1 FROM taxonomy_classification_inputs input
 LEFT JOIN taxonomy_classification_source_versions version ON version.tenant_id=input.tenant_id
 AND version.feedback_record_id=input.feedback_record_id
 WHERE input.tenant_id=job.tenant_id AND input.job_id=job.id AND version.version IS DISTINCT FROM input.change_version)`

// Explicit review of paused work checks the full frozen source roster as well as metadata.
// Source locks last only for this transaction; no provider call runs here.
func reviewTaxonomyJobSnapshot(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun,
) (bool, error) {
	current, err := classificationSnapshotCurrent(ctx, transaction, job, run)
	if err != nil || !current {
		return current, err
	}

	current, err = lockClassificationSources(ctx, transaction, job, nil)
	if err != nil || !current {
		return current, err
	}

	var sameVersions bool
	if err := transaction.QueryRow(ctx, `SELECT `+taxonomyJobSourceVersionsMatch+`
 FROM taxonomy_classification_jobs job WHERE job.tenant_id=$1 AND job.id=$2`, job.TenantID, job.ID).Scan(&sameVersions); err != nil {
		return false, fmt.Errorf("review frozen taxonomy source versions: %w", err)
	}

	if !sameVersions {
		return false, setClassificationJobTerminal(ctx, transaction, job, "stale", "source_version_changed")
	}

	// Erasure may have committed while the source locks waited, discarding staged meanings and
	// cascading their input/version rows. Recheck metadata after those locks establish the snapshot.
	return classificationSnapshotCurrent(ctx, transaction, job, run)
}
