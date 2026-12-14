package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/models"
)

// DeferIncomingClassification rotates failed admission out of the bounded inventory.
// A replaced run returns a zero time without deferring its replacement. No provider work occurs here.
func (r *TaxonomyJobsRepository) DeferIncomingClassification(ctx context.Context, tenantID string,
	expectedRunID uuid.UUID, expectedGeneration int64,
) (time.Time, error) {
	var next time.Time

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		scope := models.TaxonomyScope{ScopeType: models.TaxonomyScopeTypeDirectory, TenantID: tenantID}
		if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, taxonomyScopeLockKey(scope)); err != nil {
			return fmt.Errorf("lock incoming admission scope: %w", err)
		}

		err := transaction.QueryRow(ctx, `INSERT INTO taxonomy_classification_admissions
 (tenant_id,run_id,attempts,last_attempt_at,next_attempt_at,reason)
 SELECT tenant_id,run_id,1,clock_timestamp(),clock_timestamp()+interval '1 minute','snapshot_unavailable'
 FROM taxonomy_active_runs active WHERE active.tenant_id=$1 AND active.run_id=$2
 AND active.scope_type='directory' AND active.source_type='' AND active.source_id='' AND active.field_id=''
 AND EXISTS(SELECT 1 FROM taxonomy_runs run WHERE run.id=active.run_id AND run.tenant_id=$1
 AND run.incoming_admission_generation=$3)
 ON CONFLICT(tenant_id) DO UPDATE SET run_id=EXCLUDED.run_id,
 attempts=CASE WHEN taxonomy_classification_admissions.run_id=EXCLUDED.run_id
 THEN LEAST(16,taxonomy_classification_admissions.attempts+1) ELSE 1 END,
 last_attempt_at=clock_timestamp(),
 next_attempt_at=clock_timestamp()+CASE WHEN taxonomy_classification_admissions.run_id=EXCLUDED.run_id
 THEN LEAST(300,60*power(2,LEAST(3,taxonomy_classification_admissions.attempts))) ELSE 60 END * interval '1 second',
 reason='snapshot_unavailable' RETURNING next_attempt_at`, tenantID, expectedRunID, expectedGeneration).Scan(&next)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("store snapshot-bound admission retry: %w", err)
		}

		return nil
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("defer incoming taxonomy admission: %w", err)
	}

	return next, nil
}
