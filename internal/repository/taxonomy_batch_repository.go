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

// ClaimClassificationBatch leases one bounded batch. Provider calls never hold database locks.
func (r *TaxonomyJobsRepository) ClaimClassificationBatch(ctx context.Context, tenantID string,
	jobID uuid.UUID,
) (*models.TaxonomyClassificationBatch, error) {
	// Commit interrupted-attempt reconciliation before a later source lock can be acquired.
	if err := r.reconcileInterruptedClassification(ctx, tenantID, jobID); err != nil {
		return nil, err
	}

	var batch *models.TaxonomyClassificationBatch

	checkCompletion := false

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		job, run, err := lockClassificationJob(ctx, transaction, tenantID, jobID)
		if err != nil {
			return err
		}

		if job.State != "queued" && job.State != "running" {
			return nil
		}

		current, err := classificationSnapshotCurrent(ctx, transaction, job, run)
		if err != nil || !current {
			return err
		}

		if job.Phase != "classification" {
			return huberrors.NewConflictError("topic discovery has not completed")
		}

		if models.IsPermanentTaxonomyProviderFailure(models.TaxonomyClassifyUnsupported, job.Reason) {
			checkCompletion = true

			return nil
		}

		token, err := leaseTaxonomyBatch(ctx, transaction, job)
		if err != nil {
			return err
		}

		request, _, err := readTaxonomyJobVocabulary(ctx, transaction, job, run)
		if err != nil || request == nil {
			return err
		}

		if err := readTaxonomyBatchInputs(ctx, transaction, job, request); err != nil {
			return err
		}

		if job.State == "stale" {
			return nil
		}

		if err := packTaxonomyBatch(request, nil, false); err != nil {
			return err
		}

		if len(request.Records) == 0 {
			checkCompletion = true

			return releaseTaxonomyBatch(ctx, transaction, job, token)
		}

		admitted, err := reserveTaxonomyComputeBatch(ctx, transaction, job, token)
		if err != nil || !admitted {
			return err
		}

		ids := make([]uuid.UUID, 0, len(request.Records))
		for _, record := range request.Records {
			ids = append(ids, record.ID)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_inputs SET attempts=attempts+1,updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=ANY($3)`, tenantID, jobID, ids); err != nil {
			return fmt.Errorf("record compute attempt: %w", err)
		}

		var attempt int
		if err := transaction.QueryRow(ctx, `SELECT provider_retry_count+1
 FROM taxonomy_classification_jobs
 WHERE tenant_id=$1
 AND id=$2`,
			tenantID, jobID).Scan(&attempt); err != nil {
			return fmt.Errorf("read provider retry ordinal: %w", err)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs SET state='running',updated_at=NOW()
 WHERE tenant_id=$1 AND id=$2`, tenantID, jobID); err != nil {
			return fmt.Errorf("start classification batch: %w", err)
		}

		batch = &models.TaxonomyClassificationBatch{Token: token, Attempt: attempt, Request: *request}
		// Offered proposals advance the request past the curated revision (they publish as one
		// more); only a proposal-free live vocabulary is exactly the job's rebased revision.
		if isLiveTreeTaxonomyJob(job.Kind) && request.TreeRevision == job.TreeRevision {
			revision := request.TreeRevision
			batch.MatchedTreeRevision = &revision
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("claim taxonomy batch: %w", err)
	}

	if checkCompletion {
		finished, err := r.FinalizeClassificationJob(ctx, tenantID, jobID)
		if err != nil {
			return nil, err
		}

		if !finished {
			return nil, huberrors.NewConflictError("the selected originals were erased; retry the remaining work")
		}
	}

	return batch, nil
}

func (r *TaxonomyJobsRepository) reconcileInterruptedClassification(ctx context.Context, tenantID string, jobID uuid.UUID) error {
	return withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		job, _, err := lockClassificationJob(ctx, transaction, tenantID, jobID)
		if err != nil {
			return err
		}

		if job.State != "queued" && job.State != "running" {
			return nil
		}
		// A crashed provider call consumes an attempt too; repeated crashes cannot loop forever.
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_inputs SET state='failed',updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND state='pending' AND attempts >= $3
 AND NOT EXISTS(SELECT 1 FROM taxonomy_classification_leases lease WHERE lease.tenant_id=$1
 AND lease.job_id=$2 AND lease.expires_at>clock_timestamp())`, tenantID, jobID,
			models.TaxonomyJobMaxAttempts); err != nil {
			return fmt.Errorf("bound interrupted classification attempts: %w", err)
		}

		return nil
	})
}

func lockClassificationJob(ctx context.Context, transaction tenantWriteTx, tenantID string,
	jobID uuid.UUID,
) (*models.TaxonomyJob, *models.TaxonomyRun, error) {
	observed, err := scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+`
 WHERE tenant_id=$1 AND id=$2`, tenantID, jobID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, huberrors.NewNotFoundError("taxonomy_job", "taxonomy job not found")
	}

	if err != nil {
		return nil, nil, fmt.Errorf("read taxonomy job receiving run: %w", err)
	}

	var run *models.TaxonomyRun

	switch observed.Kind {
	case "draft", "draft_catchup":
		run, err = lockDraftGenerationRun(ctx, transaction, observed)
	case "initial":
		run, err = lockInitialGenerationRun(ctx, transaction, observed)
	default:
		run, err = lockActiveCuratedRun(ctx, transaction, tenantID)
	}

	if err != nil {
		return nil, nil, err
	}

	job, err := scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+`
 WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, tenantID, jobID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, huberrors.NewNotFoundError("taxonomy_job", "taxonomy job not found")
	}

	if err != nil {
		return nil, nil, fmt.Errorf("lock taxonomy job: %w", err)
	}

	return job, run, nil
}

func classificationSnapshotCurrent(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	run *models.TaxonomyRun,
) (bool, error) {
	if job.Kind == "incoming" || job.Kind == "weekly" {
		enabled, err := taxonomyAutomationEnabled(ctx, transaction, job.TenantID)
		if err != nil {
			return false, err
		}

		if !enabled {
			return false, setClassificationJobTerminal(ctx, transaction, job, "stale", "automation_paused")
		}
	}

	var current bool

	snapshot := taxonomyJobMetadataSnapshotUnchanged
	if isLiveTreeTaxonomyJob(job.Kind) {
		snapshot = taxonomyLiveJobSnapshotCompatible
	}

	err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_classification_jobs job
 WHERE job.tenant_id=$1 AND job.id=$3 AND job.run_id=$2 AND `+snapshot+`)
 AND ($4::text<>'initial' OR (status='running' AND params->>'generation_mode'='initial'
 AND NOT params ? 'generation_published_at' AND NOT EXISTS(SELECT 1 FROM taxonomy_active_runs active
 WHERE active.tenant_id=$1 AND active.scope_type='directory' AND active.source_type='' AND active.source_id='' AND active.field_id='')))
 FROM taxonomy_runs WHERE tenant_id=$1 AND id=$2`, job.TenantID, run.ID, job.ID, job.Kind).Scan(&current)
	if err != nil {
		return false, fmt.Errorf("check classification snapshot: %w", err)
	}

	if current && (job.Kind == "draft" || job.Kind == "draft_catchup") {
		current, err = draftSnapshotCurrent(ctx, transaction, job, run)
		if err != nil {
			return false, err
		}
	}

	if !current {
		return false, setClassificationJobTerminal(ctx, transaction, job, "stale", "snapshot_changed")
	}

	if isLiveTreeTaxonomyJob(job.Kind) {
		if err := rebaseLiveTaxonomyJob(ctx, transaction, job, run); err != nil {
			return false, err
		}
	}

	return true, nil
}

func readClassificationTopics(ctx context.Context, transaction tenantWriteTx, runID, rootID uuid.UUID,
	request *models.TaxonomyClassifyRequest,
) error {
	rows, err := transaction.Query(ctx, `SELECT id,CASE WHEN parent_id=$2 THEN NULL ELSE parent_id END,label,matching_synonyms
 FROM taxonomy_nodes WHERE run_id=$1 AND node_type<>'root' AND removed_at IS NULL ORDER BY id LIMIT $3`,
		runID, rootID, models.TaxonomyClassifyTopicLimit+1)
	if err != nil {
		return fmt.Errorf("read classification vocabulary: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var topic models.TaxonomyClassifyTopic
		if err := rows.Scan(&topic.ID, &topic.ParentID, &topic.Label, &topic.Aliases); err != nil {
			return fmt.Errorf("scan classification vocabulary: %w", err)
		}

		request.Topics = append(request.Topics, topic)
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate classification vocabulary: %w", err)
	}

	return nil
}

func readTaxonomyBatchInputs(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	request *models.TaxonomyClassifyRequest,
) error {
	// Select only bounded metadata before expanding original-text/hash expressions. The materialized
	// barrier also keeps PostgreSQL from planning expensive expression work for the whole history.
	const (
		projection = `SELECT fr.id,COALESCE(taxonomy_original_answer_text(fr),''),input.source_hash,
 COALESCE(fr.field_label,''),` + taxonomyOriginalTranslationSQL + `,input.input_hash=taxonomy_classification_input_hash(fr)
 AND ` + taxonomyEligibleOriginalTextSQL + ` IS NOT NULL
 FROM selected JOIN taxonomy_classification_inputs input ON input.feedback_record_id=selected.feedback_record_id
 AND input.tenant_id=$1 AND input.job_id=$2
 JOIN feedback_records fr ON fr.id=input.feedback_record_id AND fr.tenant_id=input.tenant_id
 ORDER BY fr.id FOR SHARE OF fr`
		classificationQuery = `WITH selected AS MATERIALIZED (
 SELECT feedback_record_id FROM taxonomy_classification_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND state='pending' AND attempts<$3
 ORDER BY feedback_record_id LIMIT $4
 ) ` + projection
		discoveryQuery = `WITH selected AS MATERIALIZED (
 SELECT feedback_record_id FROM taxonomy_discovery_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND state='pending' AND attempts<$3
 ORDER BY position LIMIT $4
 ) ` + projection
	)

	query := classificationQuery
	if job.Phase == "discovery" {
		query = discoveryQuery
	}

	rows, err := transaction.Query(ctx, query, job.TenantID, job.ID, models.TaxonomyJobMaxAttempts,
		models.TaxonomyClassifyRecordLimit)
	if err != nil {
		return fmt.Errorf("read original classification inputs: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			record  models.TaxonomyClassifyRecord
			current bool
		)
		if err := rows.Scan(&record.ID, &record.Text, &record.SourceHash, &record.Question, &record.Translation, &current); err != nil {
			return fmt.Errorf("scan original classification input: %w", err)
		}

		if !current {
			rows.Close()

			request.Records = nil

			return setClassificationJobTerminal(ctx, transaction, job, "stale", "source_changed")
		}

		request.Records = append(request.Records, record)
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate original classification inputs: %w", err)
	}

	return nil
}

func setClassificationJobTerminal(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	state, reason string,
) error {
	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs SET state=$3,reason=NULLIF($4,''),updated_at=NOW()
 WHERE tenant_id=$1 AND id=$2`, job.TenantID, job.ID, state, reason); err != nil {
		return fmt.Errorf("finish taxonomy job: %w", err)
	}

	if err := finishInitialGenerationFailure(ctx, transaction, job, state); err != nil {
		return err
	}

	if err := finishDraftGenerationFailure(ctx, transaction, job, state); err != nil {
		return err
	}

	if state != "completed" && job.Kind == "incoming" {
		// No source row is acquired after this receipt update. Source writers lock their source first.
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_changes SET claimed_job_id=NULL
 WHERE tenant_id=$1 AND claimed_job_id=$2`, job.TenantID, job.ID); err != nil {
			return fmt.Errorf("release unfinished incoming changes: %w", err)
		}
	}

	job.State = state
	if state == "stale" && job.Kind == "weekly" {
		// An invalidated snapshot did no complete weekly work. Retry after a bounded cooldown;
		// a pause needs no cooldown because admission remains disabled until re-enabled.
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_weekly_schedules schedule
 SET next_due_at=clock_timestamp()+CASE WHEN $3='automation_paused' THEN interval '0 seconds'
 ELSE interval '1 minute' END,attempts=0 FROM taxonomy_classification_jobs stale
 WHERE stale.tenant_id=$1 AND stale.id=$2 AND schedule.tenant_id=stale.tenant_id
 AND schedule.run_id=stale.run_id`, job.TenantID, job.ID, reason); err != nil {
			return fmt.Errorf("retain stale weekly due interval: %w", err)
		}
	}

	return settleTaxonomyComputeLease(ctx, transaction, taxonomyLeaseSettlement{
		tenantID: job.TenantID, jobID: job.ID, conservative: true,
	})
}
