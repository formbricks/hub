package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func lockInitialGenerationRun(ctx context.Context, transaction tenantWriteTx,
	job *models.TaxonomyJob,
) (*models.TaxonomyRun, error) {
	scope := models.TaxonomyScope{ScopeType: models.TaxonomyScopeTypeDirectory, TenantID: job.TenantID}
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, taxonomyScopeLockKey(scope)); err != nil {
		return nil, fmt.Errorf("lock private generation scope: %w", err)
	}

	run, err := queryTaxonomyRun(ctx, transaction, taxonomyRunSelect+`
 FROM taxonomy_runs WHERE id=$1 AND tenant_id=$2 FOR UPDATE`, job.RunID, job.TenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.NewNotFoundError("taxonomy_run", "taxonomy run not found")
	}

	if err != nil {
		return nil, fmt.Errorf("lock private generation run: %w", err)
	}

	return run, nil
}

// Called only after complete source/context/curation checks while the dataset and source locks are held.
// The pointer, visible nodes, assignments and completed status commit in this same transaction.
func activateInitialGeneration(ctx context.Context, transaction tenantWriteTx,
	job *models.TaxonomyJob, run *models.TaxonomyRun,
) error {
	if job.Kind != "initial" {
		return nil
	}

	updated, err := transaction.Exec(ctx, `UPDATE taxonomy_runs SET status='succeeded',
 started_at=COALESCE(started_at,created_at),finished_at=clock_timestamp(),updated_at=clock_timestamp(),
 node_count=(SELECT count(*) FROM taxonomy_nodes WHERE run_id=$2 AND removed_at IS NULL),
 cluster_count=(SELECT count(*) FROM taxonomy_nodes WHERE run_id=$2 AND parent_id=$3 AND removed_at IS NULL),
 params=params||jsonb_build_object('generation_published_at',clock_timestamp())
 WHERE tenant_id=$1 AND id=$2 AND status='running' AND params->>'generation_mode'='initial'
 AND NOT params ? 'generation_published_at'`, job.TenantID, run.ID, job.TreeID)
	if err != nil {
		return fmt.Errorf("complete initial taxonomy generation: %w", err)
	}

	if updated.RowsAffected() != 1 {
		return huberrors.NewConflictError("the initial generation snapshot is no longer publishable")
	}

	inserted, err := transaction.Exec(ctx, `INSERT INTO taxonomy_active_runs
 (tenant_id,scope_type,source_type,source_id,field_id,run_id)
 VALUES($1,'directory','','','',$2) ON CONFLICT DO NOTHING`, job.TenantID, run.ID)
	if err != nil {
		return fmt.Errorf("publish initial taxonomy routing: %w", err)
	}

	if inserted.RowsAffected() != 1 {
		return huberrors.NewConflictError("a live tree was published before this initial generation")
	}

	run.Status = models.TaxonomyRunStatusSucceeded

	return nil
}

func finishInitialGenerationFailure(ctx context.Context, transaction tenantWriteTx,
	job *models.TaxonomyJob, state string,
) error {
	if job.Kind != "initial" || (state != "failed" && state != "unsupported" && state != "stale") {
		return nil
	}

	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_runs SET status='failed',
 error='Initial topic generation did not complete.',error_code='generation_failed',
 finished_at=clock_timestamp(),updated_at=clock_timestamp()
 WHERE tenant_id=$1 AND id=$2 AND status IN ('pending','running')
 AND params->>'generation_mode'='initial' AND NOT params ? 'generation_published_at'`, job.TenantID, job.RunID); err != nil {
		return fmt.Errorf("finish failed initial generation run: %w", err)
	}

	return nil
}
