package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/jobqueue"
	"github.com/formbricks/hub/internal/models"
)

// ListRunnableClassificationJobs is the operator scheduler's bounded, metadata-only inventory.
// It never returns source text, documents or assignments; each dispatched worker must re-check
// its receiving tenant through ClaimClassificationBatch before accessing those resources.
func (r *TaxonomyJobsRepository) ListRunnableClassificationJobs(ctx context.Context) ([]models.TaxonomyRunnableJob, error) {
	inFlight := jobqueue.InFlightStates()

	states := make([]string, 0, len(inFlight))
	for _, state := range inFlight {
		states = append(states, string(state))
	}

	rows, err := r.db.Query(ctx, `SELECT job.tenant_id,job.id FROM taxonomy_classification_jobs job
 WHERE job.state IN ('queued','running') AND NOT EXISTS(SELECT 1 FROM river_job queued
 WHERE queued.kind='taxonomy_classification' AND queued.args->>'tenant_id'=job.tenant_id
 AND queued.args->>'job_id'=job.id::text AND queued.state=ANY($2::river_job_state[]))
 ORDER BY job.updated_at,job.id LIMIT $1`, models.TaxonomyDispatchLimit, states)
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

// ListIncomingClassificationTenants includes obsolete paused owners even when every receipt is claimed.
// Only tenant identities cross this operator boundary; PrepareIncomingJob rechecks policy and scope.
func (r *TaxonomyJobsRepository) ListIncomingClassificationTenants(ctx context.Context) ([]string, error) {
	rows, err := r.db.Query(ctx, `SELECT change.tenant_id FROM taxonomy_classification_changes change
 JOIN tenant_settings settings ON settings.tenant_id=change.tenant_id
 JOIN taxonomy_active_runs active ON active.tenant_id=change.tenant_id AND active.scope_type='directory'
 AND active.source_type='' AND active.source_id='' AND active.field_id=''
 LEFT JOIN taxonomy_classification_admissions retry ON retry.tenant_id=change.tenant_id AND retry.run_id=active.run_id
 WHERE (change.claimed_job_id IS NULL OR EXISTS(SELECT 1 FROM taxonomy_classification_jobs owner
 WHERE owner.tenant_id=change.tenant_id AND owner.id=change.claimed_job_id AND owner.kind='incoming'
 AND owner.state='incomplete' AND owner.reason='processing_budget'))
 AND settings.settings->'taxonomy_automation_enabled'='true'::jsonb
 AND (retry.tenant_id IS NULL OR retry.next_attempt_at<=clock_timestamp())
 AND NOT EXISTS(SELECT 1 FROM taxonomy_classification_jobs job WHERE job.tenant_id=change.tenant_id
 AND job.kind='incoming' AND (job.state IN ('queued','running')
 OR (job.state='incomplete' AND job.reason='processing_budget' AND `+taxonomyPausedJobSnapshotUnchanged+`)))
 GROUP BY change.tenant_id,retry.last_attempt_at
 ORDER BY COALESCE(retry.last_attempt_at,min(change.created_at)),change.tenant_id LIMIT $1`, models.TaxonomyDispatchLimit)
	if err != nil {
		return nil, fmt.Errorf("list incoming taxonomy dataset identities: %w", err)
	}
	defer rows.Close()

	tenants := make([]string, 0)

	for rows.Next() {
		var tenantID string
		if err := rows.Scan(&tenantID); err != nil {
			return nil, fmt.Errorf("scan incoming dataset identity: %w", err)
		}

		tenants = append(tenants, tenantID)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate incoming dataset identities: %w", err)
	}

	return tenants, nil
}

// FindRunnableIncomingClassificationJob recovers a committed admission after an enqueue failure.
// At most one incoming job is open per dataset, enforced under the dataset publication lock.
func (r *TaxonomyJobsRepository) FindRunnableIncomingClassificationJob(ctx context.Context,
	tenantID string,
) (*models.TaxonomyRunnableJob, error) {
	var job models.TaxonomyRunnableJob

	err := r.db.QueryRow(ctx, `SELECT tenant_id,id FROM taxonomy_classification_jobs
 WHERE tenant_id=$1 AND kind='incoming' AND state IN ('queued','running') ORDER BY updated_at,id LIMIT 1`, tenantID).
		Scan(&job.TenantID, &job.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.ErrNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("read dataset pending incoming classification: %w", err)
	}

	return &job, nil
}
