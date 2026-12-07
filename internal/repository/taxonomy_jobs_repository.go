package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

var errStoredTaxonomyContextInvalid = errors.New("stored applied taxonomy context is invalid")

// TaxonomyJobsRepository owns frozen input membership, checkpoints and additive publication.
type TaxonomyJobsRepository struct{ db *pgxpool.Pool }

// NewTaxonomyJobsRepository uses the same tenant and dataset serialization as curated edits.
func NewTaxonomyJobsRepository(db *pgxpool.Pool) *TaxonomyJobsRepository {
	return &TaxonomyJobsRepository{db: db}
}

const classificationJobSelect = `SELECT id,tenant_id,kind,state,phase,
 discovery_record_count,discovery_completed_count,discovery_candidate_count,tree_id,tree_revision,
 graph_id,graph_revision,configuration_revision,record_count,completed_count,failed_count,excluded_count,
 reason,cutoff,created_at,updated_at FROM taxonomy_classification_jobs`

func scanClassificationJob(row pgx.Row) (*models.TaxonomyJob, error) {
	var result models.TaxonomyJob

	j := &result
	if err := row.Scan(&j.ID, &j.TenantID, &j.Kind, &j.State, &j.Phase,
		&j.DiscoveryRecordCount, &j.DiscoveryCompletedCount, &j.DiscoveryCandidateCount, &j.TreeID, &j.TreeRevision,
		&j.Context.GraphID, &j.Context.Revision, &j.Context.ConfigurationRevision,
		&j.RecordCount, &j.CompletedCount, &j.FailedCount, &j.ExcludedCount, &j.Reason,
		&j.Cutoff, &j.CreatedAt, &j.UpdatedAt); err != nil {
		return nil, fmt.Errorf("scan taxonomy job: %w", err)
	}

	return &result, nil
}

// GetJob never resolves a job outside the receiving tenant, including a known foreign job UUID.
func (r *TaxonomyJobsRepository) GetJob(ctx context.Context, tenantID string, id uuid.UUID) (*models.TaxonomyJob, error) {
	row, err := scanClassificationJob(r.db.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND id=$2`, tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.NewNotFoundError("taxonomy_job", "taxonomy job not found")
	}

	if err != nil {
		return nil, fmt.Errorf("read taxonomy job: %w", err)
	}

	return row, nil
}

// CreateRefresh freezes committed source membership once; a retry never adds later arrivals to it.
func (r *TaxonomyJobsRepository) CreateRefresh(ctx context.Context, req models.CreateTaxonomyRefreshRequest) (*models.TaxonomyJob, error) {
	requestHash, err := curationRequestHash(req)
	if err != nil {
		return nil, err
	}

	var result *models.TaxonomyJob

	err = withTenantWritePoolTx(ctx, r.db, []string{req.TenantID}, func(transaction tenantWriteTx) error {
		run, err := lockActiveCuratedRun(ctx, transaction, req.TenantID)
		if err != nil {
			return err
		}

		replay, readErr := readClassificationJobRequest(ctx, transaction, req.TenantID, req.MutationID, requestHash)
		if readErr == nil {
			result = replay

			return nil
		}

		if !errors.Is(readErr, pgx.ErrNoRows) {
			return fmt.Errorf("read Refresh retry receipt: %w", readErr)
		}

		if err := requireCurationRevision(run, req.ExpectedRevision); err != nil {
			return err
		}

		var rootID uuid.UUID
		if err := transaction.QueryRow(ctx, `SELECT id FROM taxonomy_nodes WHERE run_id=$1 AND node_type='root' AND removed_at IS NULL`,
			run.ID).Scan(&rootID); err != nil {
			return fmt.Errorf("read live tree identity: %w", err)
		}

		if req.TreeID != rootID {
			return huberrors.NewConflictError("the live tree changed; reload before Refresh")
		}

		applied, err := scanTaxonomyContext(transaction.QueryRow(ctx, taxonomyContextSelect, req.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			applied = models.EmptyTaxonomyContext(req.TenantID)
		} else if err != nil {
			return fmt.Errorf("read Refresh context: %w", err)
		}

		existing, readErr := scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND kind='refresh'
 AND state IN ('queued','running')`, req.TenantID))
		if readErr == nil {
			var sameVocabulary bool
			if err := transaction.QueryRow(ctx, `SELECT tree_hash=taxonomy_classification_tree_hash($3)
 FROM taxonomy_classification_jobs WHERE tenant_id=$1 AND id=$2`, req.TenantID, existing.ID, run.ID).Scan(&sameVocabulary); err != nil {
				return fmt.Errorf("compare Refresh vocabulary: %w", err)
			}

			if sameVocabulary && existing.TreeID == rootID && existing.TreeRevision == run.CurationRevision &&
				existing.Context.ConfigurationRevision == applied.ConfigurationRevision {
				result = existing

				return recordClassificationJobRequest(ctx, transaction, req.TenantID, req.MutationID, existing.ID, requestHash)
			}

			if err := setClassificationJobTerminal(ctx, transaction, existing, "stale", "snapshot_changed"); err != nil {
				return err
			}
		} else if !errors.Is(readErr, pgx.ErrNoRows) {
			return fmt.Errorf("read active Refresh: %w", readErr)
		}

		document, _, err := applied.Document.CanonicalContent()
		if err != nil {
			return errStoredTaxonomyContextInvalid
		}

		id := uuid.New()
		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_classification_jobs
   (id,tenant_id,run_id,tree_id,tree_revision,tree_hash,kind,actor_id,
    configuration_revision,graph_id,graph_revision,context_document)
   VALUES($1,$2,$3,$4,$5,taxonomy_classification_tree_hash($3),'refresh',$6,$7,$8,$9,$10::jsonb)`,
			id, req.TenantID, run.ID, rootID, run.CurationRevision, req.ActorID,
			applied.ConfigurationRevision, applied.GraphID, applied.GraphRevision, document); err != nil {
			return fmt.Errorf("create durable Refresh: %w", err)
		}

		if err := recordClassificationJobRequest(ctx, transaction, req.TenantID, req.MutationID, id, requestHash); err != nil {
			return err
		}

		var included, excluded int64
		// One SQL snapshot counts original answers and exclusions, with source locks held only until commit.
		// No provider work runs here, and no raw answer text is copied to staging.
		err = transaction.QueryRow(ctx, `WITH inputs AS MATERIALIZED (
   SELECT fr.id,`+taxonomyEligibleOriginalTextSQL+` IS NOT NULL AS eligible,
    CASE WHEN `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL
     THEN encode(sha256(convert_to(`+taxonomyOriginalAnswerTextSQL+`,'UTF8')),'hex') END AS source_hash,
    CASE WHEN `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL THEN taxonomy_classification_input_hash(fr) END AS input_hash,
    (SELECT change.version FROM taxonomy_classification_changes change
     WHERE change.tenant_id=fr.tenant_id AND change.feedback_record_id=fr.id) AS change_version
   FROM feedback_records fr WHERE fr.tenant_id=$2 FOR SHARE
  ), frozen AS (
   INSERT INTO taxonomy_classification_inputs(job_id,tenant_id,feedback_record_id,source_hash,input_hash,change_version)
   SELECT $1,$2,id,source_hash,input_hash,change_version FROM inputs WHERE eligible RETURNING feedback_record_id
  ) SELECT (SELECT count(*) FROM frozen),(SELECT count(*) FROM inputs WHERE NOT eligible)`, id, req.TenantID).Scan(&included, &excluded)
		if err != nil {
			return fmt.Errorf("freeze Refresh history: %w", err)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs SET record_count=$3,excluded_count=$4,cutoff=clock_timestamp()
   WHERE id=$1 AND tenant_id=$2`, id, req.TenantID, included, excluded); err != nil {
			return fmt.Errorf("save Refresh cutoff: %w", err)
		}

		if err := freezeTaxonomyDiscoverySample(ctx, transaction, req.TenantID, id, run.ID, included); err != nil {
			return err
		}

		saved, err := scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND id=$2`, req.TenantID, id))
		if err != nil {
			return fmt.Errorf("read created Refresh: %w", err)
		}

		result = saved

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}
