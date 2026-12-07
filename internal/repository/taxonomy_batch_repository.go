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
	var batch *models.TaxonomyClassificationBatch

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

		token := uuid.New()

		leased, err := transaction.Exec(ctx, `INSERT INTO taxonomy_classification_leases(tenant_id,job_id,token,expires_at)
 VALUES($1,$2,$3,clock_timestamp()+interval '180 seconds') ON CONFLICT(tenant_id) DO UPDATE
 SET job_id=EXCLUDED.job_id,token=EXCLUDED.token,expires_at=EXCLUDED.expires_at
 WHERE taxonomy_classification_leases.expires_at <= clock_timestamp()`, tenantID, jobID, token)
		if err != nil {
			return fmt.Errorf("lease classification batch: %w", err)
		}

		if leased.RowsAffected() != 1 {
			return huberrors.NewConflictError("another taxonomy batch is running for this dataset")
		}
		// A crashed provider call consumes an attempt too; repeated crashes cannot loop forever.
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_inputs SET state='failed',updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND state='pending' AND attempts >= $3`, tenantID, jobID,
			models.TaxonomyJobMaxAttempts); err != nil {
			return fmt.Errorf("bound interrupted classification attempts: %w", err)
		}

		request := models.TaxonomyClassifyRequest{
			TenantID: tenantID, JobID: jobID.String(), TreeID: job.TreeID, TreeRevision: job.TreeRevision,
			Context: models.TaxonomyClassifyContext{GraphID: job.Context.GraphID, Revision: job.Context.Revision},
			Topics:  []models.TaxonomyClassifyTopic{}, Records: []models.TaxonomyClassifyRecord{},
		}
		if job.Context.Revision > 0 {
			if err := transaction.QueryRow(ctx, `SELECT context_document::text FROM taxonomy_classification_jobs
 WHERE tenant_id=$1 AND id=$2`, tenantID, jobID).Scan(&request.Context.Document); err != nil {
				return fmt.Errorf("read frozen classification context: %w", err)
			}
		}

		if err := readClassificationTopics(ctx, transaction, run.ID, job.TreeID, &request); err != nil {
			return err
		}

		if err := readClassificationInputs(ctx, transaction, job, &request); err != nil {
			return err
		}

		if job.State == "stale" {
			return nil
		}

		if len(request.Records) == 0 {
			_, err := finishClassificationInputs(ctx, transaction, job, run)

			return err
		}

		ids := make([]uuid.UUID, 0, len(request.Records))
		for _, record := range request.Records {
			ids = append(ids, record.ID)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_inputs SET attempts=attempts+1,updated_at=NOW()
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=ANY($3)`, tenantID, jobID, ids); err != nil {
			return fmt.Errorf("record classification attempt: %w", err)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs SET state='running',updated_at=NOW()
 WHERE tenant_id=$1 AND id=$2`, tenantID, jobID); err != nil {
			return fmt.Errorf("start classification batch: %w", err)
		}

		batch = &models.TaxonomyClassificationBatch{Token: token, Request: request}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("claim taxonomy batch: %w", err)
	}

	return batch, nil
}

func lockClassificationJob(ctx context.Context, transaction tenantWriteTx, tenantID string,
	jobID uuid.UUID,
) (*models.TaxonomyJob, *models.TaxonomyRun, error) {
	run, err := lockActiveCuratedRun(ctx, transaction, tenantID)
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

	err := transaction.QueryRow(ctx, `SELECT $3=curation_revision AND EXISTS(
 SELECT 1 FROM taxonomy_nodes WHERE id=$4 AND run_id=$2 AND node_type='root' AND removed_at IS NULL)
 AND COALESCE((SELECT configuration_revision FROM taxonomy_applied_contexts WHERE tenant_id=$1),0)=$5
 AND taxonomy_classification_tree_hash($2)=(SELECT tree_hash FROM taxonomy_classification_jobs WHERE tenant_id=$1 AND id=$6)
 FROM taxonomy_runs WHERE tenant_id=$1 AND id=$2`, job.TenantID, run.ID, job.TreeRevision, job.TreeID,
		job.Context.ConfigurationRevision, job.ID).Scan(&current)
	if err != nil {
		return false, fmt.Errorf("check classification snapshot: %w", err)
	}

	if !current {
		return false, setClassificationJobTerminal(ctx, transaction, job, "stale", "snapshot_changed")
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

func readClassificationInputs(ctx context.Context, transaction tenantWriteTx, job *models.TaxonomyJob,
	request *models.TaxonomyClassifyRequest,
) error {
	rows, err := transaction.Query(ctx, `SELECT fr.id,COALESCE(taxonomy_original_answer_text(fr),''),input.source_hash,
 COALESCE(fr.field_label,''),fr.value_text_translated,input.input_hash=taxonomy_classification_input_hash(fr)
 AND `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL
 FROM taxonomy_classification_inputs input JOIN feedback_records fr
 ON fr.id=input.feedback_record_id AND fr.tenant_id=input.tenant_id
 WHERE input.tenant_id=$1 AND input.job_id=$2 AND input.state='pending' AND input.attempts<$3
 ORDER BY fr.id LIMIT $4 FOR SHARE OF fr`, job.TenantID, job.ID, models.TaxonomyJobMaxAttempts,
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

	if state == "stale" && job.Kind == "incoming" {
		// No source row is acquired after this receipt update. Source writers lock their source first.
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_changes SET claimed_job_id=NULL
 WHERE tenant_id=$1 AND claimed_job_id=$2`, job.TenantID, job.ID); err != nil {
			return fmt.Errorf("release stale incoming changes: %w", err)
		}
	}

	job.State = state
	if _, err := transaction.Exec(ctx, `DELETE FROM taxonomy_classification_leases WHERE tenant_id=$1 AND job_id=$2`,
		job.TenantID, job.ID); err != nil {
		return fmt.Errorf("release taxonomy job lease: %w", err)
	}

	return nil
}
