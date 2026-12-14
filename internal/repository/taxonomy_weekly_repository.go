package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// This global operator inventory returns identities only. Admission rechecks tenant policy under locks.
const taxonomyWeeklyDueDatasets = `SELECT active.tenant_id,active.run_id,
 CASE WHEN schedule.run_id=active.run_id THEN schedule.next_due_at
 ELSE active.activated_at+interval '7 days' END AS due_at
 FROM taxonomy_active_runs active
 JOIN taxonomy_runs run ON run.id=active.run_id AND run.tenant_id=active.tenant_id AND run.status='succeeded'
 JOIN tenant_settings settings ON settings.tenant_id=active.tenant_id
 LEFT JOIN taxonomy_weekly_schedules schedule ON schedule.tenant_id=active.tenant_id
 WHERE active.scope_type='directory' AND active.source_type='' AND active.source_id='' AND active.field_id=''
 AND settings.settings->'taxonomy_automation_enabled'='true'::jsonb
 AND NOT EXISTS(SELECT 1 FROM taxonomy_classification_jobs job WHERE job.tenant_id=active.tenant_id
 AND job.kind IN ('refresh','weekly') AND (job.state IN ('queued','running')
 OR (job.state='incomplete' AND job.reason='processing_budget' AND ` + taxonomyPausedJobSnapshotUnchanged + `)))`

// PrepareWeeklyJob admits one finite discovery and classification snapshot for a due live dataset.
func (r *TaxonomyJobsRepository) PrepareWeeklyJob(ctx context.Context, tenantID string) (*models.TaxonomyJob, error) {
	var (
		result        *models.TaxonomyJob
		observedRunID uuid.UUID
	)

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		// Disabled datasets do not lazily adopt or mutate a live tree.
		var enabled bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tenant_settings
 WHERE tenant_id=$1 AND settings->'taxonomy_automation_enabled'='true'::jsonb)`, tenantID).Scan(&enabled); err != nil {
			return fmt.Errorf("read weekly automation opt-in: %w", err)
		}

		if !enabled {
			return nil
		}

		run, err := lockActiveDirectoryRun(ctx, transaction, tenantID)
		if errors.Is(err, huberrors.ErrNotFound) {
			return nil
		}

		if err != nil {
			return err
		}

		observedRunID = run.ID

		enabled, err = taxonomyAutomationEnabled(ctx, transaction, tenantID)
		if err != nil || !enabled {
			return err
		}

		for _, kind := range []string{"refresh", "weekly"} {
			open, readErr := readOpenTaxonomyJob(ctx, transaction, tenantID, kind)
			if errors.Is(readErr, pgx.ErrNoRows) {
				continue
			}

			if readErr != nil {
				return readErr
			}

			if open.State != "incomplete" {
				return nil
			}

			current, reviewErr := reviewTaxonomyJobSnapshot(ctx, transaction, open, run)
			if reviewErr != nil || current {
				return reviewErr
			}
		}

		var due bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM (`+taxonomyWeeklyDueDatasets+`) candidates
 WHERE tenant_id=$1 AND run_id=$2 AND due_at<=clock_timestamp())`, tenantID, run.ID).Scan(&due); err != nil {
			return fmt.Errorf("read locked weekly due time: %w", err)
		}

		if !due {
			return nil
		}

		if err := adoptLegacyTopicExclusions(ctx, transaction, run); err != nil {
			return err
		}

		var rootID uuid.UUID
		if err := transaction.QueryRow(ctx, `SELECT id FROM taxonomy_nodes
 WHERE run_id=$1 AND node_type='root' AND removed_at IS NULL`, run.ID).Scan(&rootID); err != nil {
			return fmt.Errorf("read weekly tree identity: %w", err)
		}

		applied, err := scanTaxonomyContext(transaction.QueryRow(ctx, taxonomyContextSelect, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			applied = models.EmptyTaxonomyContext(tenantID)
		} else if err != nil {
			return fmt.Errorf("read weekly applied context: %w", err)
		}

		result, err = r.createTaxonomyHistoryJob(ctx, transaction, run, taxonomyHistoryJobInput{
			treeID: rootID, kind: "weekly", actorID: "automatic-weekly", applied: applied,
		})
		if err != nil {
			return err
		}

		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_weekly_schedules(tenant_id,run_id,next_due_at)
 VALUES($1,$2,clock_timestamp()+interval '7 days') ON CONFLICT(tenant_id) DO UPDATE SET
 run_id=EXCLUDED.run_id,next_due_at=EXCLUDED.next_due_at,last_attempt_at=clock_timestamp(),attempts=0`, tenantID, run.ID); err != nil {
			return fmt.Errorf("advance weekly due time: %w", err)
		}

		return nil
	})
	if err != nil {
		if observedRunID != uuid.Nil {
			err = huberrors.NewTaxonomyAdmissionError(observedRunID, err)
		}

		return nil, fmt.Errorf("prepare weekly taxonomy work: %w", err)
	}

	return result, nil
}

// ListDueWeeklyClassificationTenants is the bounded metadata inventory for automatic discovery.
func (r *TaxonomyJobsRepository) ListDueWeeklyClassificationTenants(ctx context.Context) ([]string, error) {
	rows, err := r.db.Query(ctx, `SELECT tenant_id FROM (`+taxonomyWeeklyDueDatasets+`) candidates
 WHERE due_at<=clock_timestamp() ORDER BY due_at,tenant_id LIMIT $1`, models.TaxonomyDispatchLimit)
	if err != nil {
		return nil, fmt.Errorf("list weekly taxonomy dataset identities: %w", err)
	}
	defer rows.Close()

	tenants := make([]string, 0)

	for rows.Next() {
		var tenantID string
		if err := rows.Scan(&tenantID); err != nil {
			return nil, fmt.Errorf("scan weekly dataset identity: %w", err)
		}

		tenants = append(tenants, tenantID)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate weekly dataset identities: %w", err)
	}

	return tenants, nil
}

// DeferWeeklyClassification rotates a failed due admission without consuming the weekly interval.
// The dataset lock and due recheck prevent a late failure from changing a successful admission or replacement tree.
func (r *TaxonomyJobsRepository) DeferWeeklyClassification(ctx context.Context, tenantID string,
	expectedRunID uuid.UUID,
) (time.Time, error) {
	var next time.Time

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		scope := models.TaxonomyScope{ScopeType: models.TaxonomyScopeTypeDirectory, TenantID: tenantID}
		if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, taxonomyScopeLockKey(scope)); err != nil {
			return fmt.Errorf("lock weekly admission scope: %w", err)
		}

		err := transaction.QueryRow(ctx, `INSERT INTO taxonomy_weekly_schedules
 (tenant_id,run_id,next_due_at,last_attempt_at,attempts)
 SELECT tenant_id,run_id,clock_timestamp()+interval '1 minute',clock_timestamp(),1
 FROM (`+taxonomyWeeklyDueDatasets+`) candidates WHERE tenant_id=$1 AND run_id=$2 AND due_at<=clock_timestamp()
 ON CONFLICT(tenant_id) DO UPDATE SET run_id=EXCLUDED.run_id,
 attempts=CASE WHEN taxonomy_weekly_schedules.run_id=EXCLUDED.run_id
 THEN LEAST(16,taxonomy_weekly_schedules.attempts+1) ELSE 1 END,
 last_attempt_at=clock_timestamp(),next_due_at=clock_timestamp()+CASE WHEN taxonomy_weekly_schedules.run_id=EXCLUDED.run_id
 THEN LEAST(300,60*power(2,LEAST(3,taxonomy_weekly_schedules.attempts))) ELSE 60 END * interval '1 second'
 RETURNING next_due_at`, tenantID, expectedRunID).Scan(&next)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("store snapshot-bound weekly admission retry: %w", err)
		}

		return nil
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("defer weekly taxonomy admission: %w", err)
	}

	return next, nil
}
