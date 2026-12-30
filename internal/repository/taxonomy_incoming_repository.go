package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// PrepareIncomingJob freezes pending original changes for one explicitly enabled dataset.
func (r *TaxonomyJobsRepository) PrepareIncomingJob(ctx context.Context, tenantID string) (*models.TaxonomyJob, error) {
	for range 2 {
		job, obsolete, err := r.prepareIncomingJob(ctx, tenantID)
		if err != nil || !obsolete {
			return job, err
		}
	}
	// A concurrent replacement that also became obsolete is left to the next bounded sweep.
	return nil, huberrors.NewConflictError("incoming snapshot changed during replacement admission")
}

func (r *TaxonomyJobsRepository) prepareIncomingJob(ctx context.Context, tenantID string) (*models.TaxonomyJob, bool, error) {
	var (
		result             *models.TaxonomyJob
		observedRunID      uuid.UUID
		observedGeneration int64
		obsolete           bool
	)

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		// This first read takes no row lock. Disabled datasets do not lazily adopt a tree.
		var enabled bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tenant_settings
 WHERE tenant_id=$1 AND settings->'taxonomy_automation_enabled'='true'::jsonb)`, tenantID).Scan(&enabled); err != nil {
			return fmt.Errorf("read taxonomy automation opt-in: %w", err)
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
		observedGeneration = run.IncomingAdmissionGeneration

		enabled, err = taxonomyAutomationEnabled(ctx, transaction, tenantID)
		if err != nil || !enabled {
			return err
		}

		if err := adoptLegacyTopicExclusions(ctx, transaction, run); err != nil {
			return err
		}

		var deferred bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_classification_admissions
 WHERE tenant_id=$1 AND run_id=$2 AND next_attempt_at>clock_timestamp())`, tenantID, run.ID).Scan(&deferred); err != nil {
			return fmt.Errorf("read incoming admission retry: %w", err)
		}

		if deferred {
			return nil
		}

		open, readErr := readOpenTaxonomyJob(ctx, transaction, tenantID, "incoming")
		if readErr == nil {
			if open.State != "incomplete" {
				return nil
			}

			current, reviewErr := reviewTaxonomyJobSnapshot(ctx, transaction, open, run)
			if reviewErr != nil || current {
				return reviewErr
			}
			// Snapshot review can release receipt row locks. Commit that release before
			// acquiring any replacement source rows, preserving source -> receipt order.
			obsolete = true

			return nil
		} else if !errors.Is(readErr, pgx.ErrNoRows) {
			return fmt.Errorf("read open incoming work: %w", readErr)
		}

		var rootID uuid.UUID
		if err := transaction.QueryRow(ctx, `SELECT id FROM taxonomy_nodes WHERE run_id=$1
 AND node_type='root' AND removed_at IS NULL`, run.ID).Scan(&rootID); err != nil {
			return fmt.Errorf("read incoming tree identity: %w", err)
		}

		applied, err := scanTaxonomyContext(transaction.QueryRow(ctx, taxonomyContextSelect, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			applied = models.EmptyTaxonomyContext(tenantID)
		} else if err != nil {
			return fmt.Errorf("read incoming applied context: %w", err)
		}

		document, _, err := applied.Document.CanonicalContent()
		if err != nil {
			return errStoredTaxonomyContextInvalid
		}

		id := uuid.New()
		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_classification_jobs
 (id,tenant_id,run_id,tree_id,tree_revision,tree_hash,kind,actor_id,
 configuration_revision,graph_id,graph_revision,context_document,budget_compute_batch_limit,budget_active_milliseconds_limit)
 VALUES($1,$2,$3,$4,$5,taxonomy_classification_tree_hash($3),'incoming','automatic-incoming',$6,$7,$8,$9::jsonb,$10,$11)`,
			id, tenantID, run.ID, rootID, run.CurationRevision, applied.ConfigurationRevision, applied.GraphID,
			applied.GraphRevision, document, r.limits.MaxComputeBatches, r.limits.ActiveComputeMilliseconds()); err != nil {
			return fmt.Errorf("create finite incoming job: %w", err)
		}

		included, excluded, err := freezeIncomingChanges(ctx, transaction, tenantID, id, run.ID)
		if err != nil {
			return err
		}

		if included+excluded == 0 {
			if _, err := transaction.Exec(ctx, `DELETE FROM taxonomy_classification_jobs WHERE tenant_id=$1 AND id=$2`, tenantID, id); err != nil {
				return fmt.Errorf("discard empty incoming reservation: %w", err)
			}

			return nil
		}

		result, err = scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND id=$2`, tenantID, id))
		if err != nil {
			return err
		}

		if _, err := transaction.Exec(ctx, `DELETE FROM taxonomy_classification_admissions WHERE tenant_id=$1`, tenantID); err != nil {
			return fmt.Errorf("clear successful incoming admission retry: %w", err)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_runs
 SET incoming_admission_generation=incoming_admission_generation+1 WHERE id=$1 AND tenant_id=$2`, run.ID, tenantID); err != nil {
			return fmt.Errorf("advance incoming admission generation: %w", err)
		}

		return nil
	})
	if err != nil {
		if observedRunID != uuid.Nil {
			failure := huberrors.NewTaxonomyAdmissionError(observedRunID, err)
			failure.Generation = observedGeneration
			err = failure
		}

		return nil, false, fmt.Errorf("prepare incoming taxonomy work: %w", err)
	}

	return result, obsolete, nil
}

// Lock order is dataset -> setting -> source -> receipt. A source trigger never takes a dataset lock.
func taxonomyAutomationEnabled(ctx context.Context, transaction tenantWriteTx, tenantID string) (bool, error) {
	var enabled bool

	err := transaction.QueryRow(ctx, `SELECT COALESCE(settings->'taxonomy_automation_enabled'='true'::jsonb,false)
 FROM tenant_settings WHERE tenant_id=$1 FOR SHARE`, tenantID).Scan(&enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("lock taxonomy automation setting: %w", err)
	}

	return enabled, nil
}

// A version an unfinished incoming job failed is not retried here, unless a publication after that job
// ended left the record pending and handed its receipt back (curation removed its match). The failed job
// records its own pending inputs in the transaction that ends it, so those never count as later; a retry
// that fails again excludes the version once more. A completed input whose receipt still exists was
// handed back on purpose, so it is retried too.
func freezeIncomingChanges(ctx context.Context, transaction tenantWriteTx, tenantID string, jobID, runID uuid.UUID,
) (int64, int64, error) {
	var included, excluded int64

	err := transaction.QueryRow(ctx, `WITH selected AS MATERIALIZED (
 SELECT feedback_record_id,version FROM taxonomy_classification_changes change WHERE tenant_id=$1 AND claimed_job_id IS NULL
 AND NOT EXISTS(SELECT 1 FROM taxonomy_classification_inputs previous
 JOIN taxonomy_classification_jobs job ON job.id=previous.job_id AND job.tenant_id=previous.tenant_id
 WHERE previous.tenant_id=change.tenant_id AND previous.feedback_record_id=change.feedback_record_id
 AND previous.change_version=change.version AND previous.state<>'completed'
 AND job.kind='incoming' AND job.state IN ('failed','unsupported','incomplete')
 AND NOT EXISTS(SELECT 1 FROM taxonomy_record_processing processing WHERE processing.run_id=$4
 AND processing.tenant_id=previous.tenant_id AND processing.feedback_record_id=previous.feedback_record_id
 AND processing.state='pending' AND processing.updated_at>job.updated_at))
 ORDER BY version,feedback_record_id LIMIT $3
 ), sources AS MATERIALIZED (
 SELECT fr.id,fr.tenant_id,selected.version,`+taxonomyEligibleOriginalTextSQL+` IS NOT NULL AS eligible,
 encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex') AS source_hash,
 taxonomy_classification_input_hash(fr) AS input_hash FROM feedback_records fr JOIN selected ON selected.feedback_record_id=fr.id
 WHERE fr.tenant_id=$1 ORDER BY fr.id FOR SHARE OF fr
 ), claimed AS (
 UPDATE taxonomy_classification_changes change SET claimed_job_id=$2 FROM sources
 WHERE change.tenant_id=$1 AND change.feedback_record_id=sources.id AND change.version=sources.version
 AND change.claimed_job_id IS NULL RETURNING change.feedback_record_id,change.version
 ), frozen AS (
 INSERT INTO taxonomy_classification_inputs(job_id,tenant_id,feedback_record_id,source_hash,input_hash,change_version)
 SELECT $2,sources.tenant_id,sources.id,sources.source_hash,sources.input_hash,sources.version FROM sources JOIN claimed
 ON claimed.feedback_record_id=sources.id AND claimed.version=sources.version WHERE sources.eligible RETURNING feedback_record_id
 ), saved AS (
 UPDATE taxonomy_classification_jobs SET record_count=(SELECT count(*) FROM frozen),
 excluded_count=(SELECT count(*) FROM claimed)-(SELECT count(*) FROM frozen),cutoff=statement_timestamp()
 WHERE tenant_id=$1 AND id=$2 RETURNING record_count,excluded_count
 ) SELECT record_count,excluded_count FROM saved`,
		tenantID, jobID, models.TaxonomyClassifyRecordLimit, runID).Scan(&included, &excluded)
	if err != nil {
		return 0, 0, fmt.Errorf("freeze incoming source versions: %w", err)
	}

	return included, excluded, nil
}
