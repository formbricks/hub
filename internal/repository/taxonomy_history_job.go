package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

type taxonomyHistoryJobInput struct {
	treeID  uuid.UUID
	kind    string
	actorID string
	applied *models.TaxonomyAppliedContext
}

// The caller holds the dataset publication lock. This snapshot remains private until atomic publication.
func (r *TaxonomyJobsRepository) createTaxonomyHistoryJob(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun,
	input taxonomyHistoryJobInput,
) (*models.TaxonomyJob, error) {
	document, _, err := input.applied.Document.CanonicalContent()
	if err != nil {
		return nil, errStoredTaxonomyContextInvalid
	}

	id := uuid.New()
	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_classification_jobs
   (id,tenant_id,run_id,tree_id,tree_revision,tree_hash,kind,actor_id,
    configuration_revision,graph_id,graph_revision,context_document,budget_compute_batch_limit,budget_active_milliseconds_limit)
   VALUES($1,$2,$3,$4,$5,taxonomy_classification_tree_hash($3),$11,$6,$7,$8,$9,$10::jsonb,$12,$13)`,
		id, run.TenantID, run.ID, input.treeID, run.CurationRevision, input.actorID,
		input.applied.ConfigurationRevision, input.applied.GraphID, input.applied.GraphRevision, document, input.kind,
		r.limits.MaxComputeBatches, r.limits.ActiveComputeMilliseconds()); err != nil {
		return nil, fmt.Errorf("create durable history job: %w", err)
	}

	var included, excluded int64
	// One MVCC statement freezes membership and cutoff. Do not explicitly lock the tenant history:
	// only inserted eligible originals receive the foreign key key-share protection. Source hash
	// rechecks fence later edits; excluded records never acquire source row locks.
	// No provider work runs here, and no raw answer text is copied to staging.
	err = transaction.QueryRow(ctx, `WITH inputs AS MATERIALIZED (
   SELECT fr.id,`+taxonomyEligibleOriginalTextSQL+` IS NOT NULL AS eligible,
    CASE WHEN `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL
     THEN encode(sha256(convert_to(`+taxonomyOriginalAnswerTextSQL+`,'UTF8')),'hex') END AS source_hash,
    CASE WHEN `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL THEN taxonomy_classification_input_hash(fr) END AS input_hash,
    (SELECT change.version FROM taxonomy_classification_source_versions change
     WHERE change.tenant_id=fr.tenant_id AND change.feedback_record_id=fr.id) AS change_version
   FROM feedback_records fr WHERE fr.tenant_id=$2
  ), frozen AS (
   INSERT INTO taxonomy_classification_inputs(job_id,tenant_id,feedback_record_id,source_hash,input_hash,change_version)
   SELECT $1,$2,id,source_hash,input_hash,change_version FROM inputs WHERE eligible RETURNING feedback_record_id
  ), saved AS (
   UPDATE taxonomy_classification_jobs SET record_count=(SELECT count(*) FROM frozen),
    excluded_count=(SELECT count(*) FROM inputs WHERE NOT eligible),cutoff=statement_timestamp()
   WHERE id=$1 AND tenant_id=$2 RETURNING record_count,excluded_count
  ) SELECT record_count,excluded_count FROM saved`, id, run.TenantID).Scan(&included, &excluded)
	if err != nil {
		return nil, fmt.Errorf("freeze taxonomy history: %w", err)
	}

	if input.kind == "draft_catchup" {
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs SET phase='classification' WHERE tenant_id=$1 AND id=$2`,
			run.TenantID, id); err != nil {
			return nil, fmt.Errorf("start draft catch-up classification: %w", err)
		}
	} else {
		if err := freezeTaxonomyDiscoverySample(ctx, transaction, run.TenantID, id, run.ID, included); err != nil {
			return nil, err
		}
	}

	// Recover explicitly requested public work after reload or from another administrator's session.
	// Automatic jobs cannot hide an unfinished Refresh, and private draft identities never replace it.
	if input.kind == "initial" || input.kind == "refresh" {
		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_runs SET
 params=params||jsonb_build_object('latest_public_job_id',$3::text),updated_at=clock_timestamp()
 WHERE tenant_id=$1 AND id=$2`, run.TenantID, run.ID, id.String()); err != nil {
			return nil, fmt.Errorf("retain public taxonomy processing cursor: %w", err)
		}
	}

	saved, err := scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND id=$2`, run.TenantID, id))
	if err != nil {
		return nil, fmt.Errorf("read created history job: %w", err)
	}

	return saved, nil
}
