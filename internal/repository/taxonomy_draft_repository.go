package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

const taxonomyDraftSelect = `SELECT id,tenant_id,run_id,base_run_id,base_tree_id,base_revision,
 job_id,state,created_at,updated_at FROM taxonomy_drafts`

func scanTaxonomyDraft(row pgx.Row) (*models.TaxonomyDraft, error) {
	var draft models.TaxonomyDraft
	if err := row.Scan(&draft.ID, &draft.TenantID, &draft.RunID, &draft.BaseRunID, &draft.BaseTreeID,
		&draft.BaseRevision, &draft.JobID, &draft.State, &draft.CreatedAt, &draft.UpdatedAt); err != nil {
		return nil, fmt.Errorf("scan taxonomy draft: %w", err)
	}

	return &draft, nil
}

// CreateDraft freezes a fresh private replacement without changing live routing or curation.
func (r *TaxonomyJobsRepository) CreateDraft(ctx context.Context, input models.CreateTaxonomyDraftInput) (*models.TaxonomyDraft, error) {
	request := input.Request
	if request.TenantID == "" || strings.TrimSpace(request.TenantID) != request.TenantID ||
		!utf8.ValidString(request.TenantID) || strings.ContainsRune(request.TenantID, 0) || utf8.RuneCountInString(request.TenantID) > 255 ||
		strings.TrimSpace(request.ActorID) == "" || !utf8.ValidString(request.ActorID) || strings.ContainsRune(request.ActorID, 0) ||
		utf8.RuneCountInString(request.ActorID) > 255 || request.TreeID == uuid.Nil || request.MutationID == uuid.Nil ||
		request.ExpectedRevision < 1 || input.MinimumAnswerCount < 1 {
		return nil, huberrors.NewValidationError("draft",
			"a tenant, actor, live tree revision, request ID and original-answer threshold are required")
	}

	hash, err := curationRequestHash(request)
	if err != nil {
		return nil, err
	}

	var draft *models.TaxonomyDraft

	err = withTenantWritePoolTx(ctx, r.db, []string{request.TenantID}, func(transaction tenantWriteTx) error {
		scope := models.TaxonomyScope{ScopeType: models.TaxonomyScopeTypeDirectory, TenantID: request.TenantID}
		if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, taxonomyScopeLockKey(scope)); err != nil {
			return fmt.Errorf("lock Start over admission: %w", err)
		}

		var (
			previousID              uuid.UUID
			previousHash, operation string
		)

		err := transaction.QueryRow(ctx, `SELECT draft_id,request_hash,operation FROM taxonomy_draft_requests
   WHERE tenant_id=$1 AND mutation_id=$2`, request.TenantID, request.MutationID).Scan(&previousID, &previousHash, &operation)
		if err == nil {
			if previousHash != hash || operation != "create" {
				return huberrors.NewConflictError("this request ID was used for a different draft operation")
			}

			draft, err = scanTaxonomyDraft(transaction.QueryRow(ctx, taxonomyDraftSelect+` WHERE tenant_id=$1 AND id=$2`,
				request.TenantID, previousID))

			return err
		}

		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read Start over retry receipt: %w", err)
		}

		live, err := lockActiveDirectoryRun(ctx, transaction, request.TenantID)
		if err != nil {
			return err
		}

		var (
			treeID   uuid.UUID
			treeHash string
		)
		if err := transaction.QueryRow(ctx, `SELECT id,taxonomy_classification_tree_hash($1) FROM taxonomy_nodes
   WHERE run_id=$1 AND node_type='root' AND removed_at IS NULL`, live.ID).Scan(&treeID, &treeHash); err != nil {
			return fmt.Errorf("read Start over live vocabulary: %w", err)
		}

		if treeID != request.TreeID || live.CurationRevision != request.ExpectedRevision {
			return huberrors.NewConflictError("the live tree changed; reload before starting over")
		}

		applied, err := scanTaxonomyContext(transaction.QueryRow(ctx, taxonomyContextSelect, request.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			applied = models.EmptyTaxonomyContext(request.TenantID)
		} else if err != nil {
			return err
		}

		draft, err = scanTaxonomyDraft(transaction.QueryRow(ctx, taxonomyDraftSelect+`
   WHERE tenant_id=$1 AND state IN ('building','ready','applying') FOR UPDATE`, request.TenantID))
		switch {
		case err == nil:
			var same bool
			if err := transaction.QueryRow(ctx, `SELECT draft.base_run_id=$2 AND draft.base_revision=$3 AND draft.base_hash=$4
    AND job.configuration_revision=$5 AND draft.state<>'applying' FROM taxonomy_drafts draft
    JOIN taxonomy_classification_jobs job ON job.id=draft.job_id AND job.tenant_id=draft.tenant_id
    WHERE draft.tenant_id=$1 AND draft.id=$6`, request.TenantID, live.ID, live.CurationRevision, treeHash,
				applied.ConfigurationRevision, draft.ID).Scan(&same); err != nil {
				return fmt.Errorf("check open draft snapshot: %w", err)
			}

			if !same {
				return huberrors.NewConflictError("discard the previous draft before rebuilding the changed live snapshot")
			}

			if draft.State == "ready" {
				current, err := draftReviewCurrent(ctx, transaction, draft)
				if err != nil {
					return err
				}

				if !current {
					return huberrors.NewConflictError("discard the previous draft before rebuilding its changed source snapshot")
				}
			}
		case errors.Is(err, pgx.ErrNoRows):
			draft, err = r.createPrivateTaxonomyDraft(ctx, transaction, live, treeID, treeHash, applied, input)
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("read open Start over draft: %w", err)
		}

		if err := checkDraftReceiptCapacity(ctx, transaction, request.TenantID, draft.ID, "create"); err != nil {
			return err
		}

		return saveDraftActionReceipt(ctx, transaction, draft.ID, models.TaxonomyDraftActionRequest{
			TenantID: request.TenantID, ActorID: request.ActorID, MutationID: request.MutationID,
		}, "create", hash)
	})
	if err != nil {
		return nil, fmt.Errorf("admit Start over draft: %w", err)
	}

	return draft, nil
}

func (r *TaxonomyJobsRepository) createPrivateTaxonomyDraft(ctx context.Context, transaction tenantWriteTx, live *models.TaxonomyRun,
	treeID uuid.UUID, treeHash string, applied *models.TaxonomyAppliedContext, input models.CreateTaxonomyDraftInput,
) (*models.TaxonomyDraft, error) {
	draftID, runID, rootID := uuid.New(), uuid.New(), uuid.New()
	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_runs
  (id,tenant_id,scope_type,source_type,source_id,field_id,field_label,status,params,record_count,embedding_count)
  VALUES($1,$2,'directory','','','',$3,'running',jsonb_build_object('generation_mode','draft','draft_id',$4::text),0,0)`,
		runID, live.TenantID, live.FieldLabel, draftID.String()); err != nil {
		return nil, fmt.Errorf("create private draft run: %w", err)
	}

	run, err := queryTaxonomyRun(ctx, transaction, taxonomyRunSelect+` FROM taxonomy_runs WHERE id=$1 AND tenant_id=$2`, runID, live.TenantID)
	if err != nil {
		return nil, err
	}

	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_nodes(id,run_id,node_type,label,original_label,level,sort_order)
  VALUES($1,$2,'root','Topics','Topics',0,0)`, rootID, runID); err != nil {
		return nil, fmt.Errorf("create private draft root: %w", err)
	}

	job, err := r.createTaxonomyHistoryJob(ctx, transaction, run, taxonomyHistoryJobInput{
		treeID: rootID, kind: "draft", actorID: input.Request.ActorID, applied: applied,
	})
	if err != nil {
		return nil, err
	}

	if job.RecordCount < int64(input.MinimumAnswerCount) {
		return nil, huberrors.NewValidationError("draft", fmt.Sprintf("at least %d eligible original answers are required; found %d",
			input.MinimumAnswerCount, job.RecordCount))
	}

	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_runs SET record_count=$3,
  params=params||jsonb_build_object('classification_job_id',$4::text) WHERE tenant_id=$1 AND id=$2`,
		live.TenantID, runID, job.RecordCount, job.ID.String()); err != nil {
		return nil, fmt.Errorf("save private draft record count: %w", err)
	}

	draft, err := scanTaxonomyDraft(transaction.QueryRow(ctx, `INSERT INTO taxonomy_drafts
  (id,tenant_id,run_id,base_run_id,base_tree_id,base_revision,base_hash,job_id,generation_job_id,state)
  VALUES($1,$2,$3,$4,$5,$6,$7,$8,$8,'building') RETURNING id,tenant_id,run_id,base_run_id,base_tree_id,base_revision,
  job_id,state,created_at,updated_at`, draftID, live.TenantID, runID, live.ID, treeID, live.CurationRevision, treeHash, job.ID))
	if err != nil {
		return nil, fmt.Errorf("save private draft snapshot: %w", err)
	}

	return draft, nil
}
