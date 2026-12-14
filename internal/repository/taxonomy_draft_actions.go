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

var errDraftRequestNotFound = errors.New("draft request receipt not found")

// ApplyDraft admits a fresh finite catch-up before atomically replacing live routing.
func (r *TaxonomyJobsRepository) ApplyDraft(ctx context.Context, draftID uuid.UUID,
	request models.TaxonomyDraftActionRequest,
) (*models.TaxonomyDraft, error) {
	hash, err := draftActionHash(draftID, request)
	if err != nil {
		return nil, err
	}

	var draft *models.TaxonomyDraft

	err = withTenantWritePoolTx(ctx, r.db, []string{request.TenantID}, func(transaction tenantWriteTx) error {
		var replayed bool

		draft, replayed, err = prepareDraftAction(ctx, transaction, draftID, request, "apply", hash)
		if err != nil || replayed {
			return err
		}

		if draft.State == "applying" || draft.State == "applied" {
			return saveDraftActionReceipt(ctx, transaction, draftID, request, "apply", hash)
		}

		if draft.State != "ready" {
			return huberrors.NewConflictError("this draft is not ready to apply")
		}

		run, err := lockDraftActionRuns(ctx, transaction, draft)
		if err != nil {
			return err
		}

		private, err := isPrivateTaxonomyGeneration(run)
		if err != nil {
			return err
		}

		if !private || run.Status != models.TaxonomyRunStatusSucceeded {
			return huberrors.NewConflictError("this draft is no longer private and ready")
		}

		current, err := draftReviewCurrent(ctx, transaction, draft)
		if err != nil {
			return err
		}

		if !current {
			return huberrors.NewConflictError("the reviewed tree, context or supporting originals changed; rebuild this draft")
		}

		applied, err := scanTaxonomyContext(transaction.QueryRow(ctx, taxonomyContextSelect, request.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			applied = models.EmptyTaxonomyContext(request.TenantID)
		} else if err != nil {
			return err
		}

		rootID, err := readDraftRoot(ctx, transaction, run)
		if err != nil {
			return err
		}

		job, err := r.createTaxonomyHistoryJob(ctx, transaction, run, taxonomyHistoryJobInput{
			treeID: rootID, kind: "draft_catchup", actorID: request.ActorID, applied: applied,
		})
		if err != nil {
			return err
		}

		updated, err := transaction.Exec(ctx, `UPDATE taxonomy_drafts SET state='applying',job_id=$3,updated_at=clock_timestamp()
    WHERE tenant_id=$1 AND id=$2 AND state='ready'`, request.TenantID, draft.ID, job.ID)
		if err != nil {
			return fmt.Errorf("start draft catch-up: %w", err)
		}

		if updated.RowsAffected() != 1 {
			return huberrors.NewConflictError("this draft is no longer ready to apply")
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_runs SET params=params||jsonb_build_object('classification_job_id',$3::text),
    updated_at=clock_timestamp() WHERE tenant_id=$1 AND id=$2`, request.TenantID, draft.RunID, job.ID.String()); err != nil {
			return fmt.Errorf("record draft catch-up progress: %w", err)
		}

		draft, err = readOwnedDraft(ctx, transaction, request.TenantID, draftID)
		if err != nil {
			return err
		}

		return saveDraftActionReceipt(ctx, transaction, draftID, request, "apply", hash)
	})
	if err != nil {
		return nil, fmt.Errorf("apply Start over draft: %w", err)
	}

	return draft, nil
}

func validateDraftAction(draftID uuid.UUID, request models.TaxonomyDraftActionRequest) error {
	if draftID == uuid.Nil || request.MutationID == uuid.Nil || request.TenantID == "" ||
		strings.TrimSpace(request.TenantID) != request.TenantID || !utf8.ValidString(request.TenantID) ||
		strings.ContainsRune(request.TenantID, 0) || utf8.RuneCountInString(request.TenantID) > 255 ||
		strings.TrimSpace(request.ActorID) == "" || !utf8.ValidString(request.ActorID) || strings.ContainsRune(request.ActorID, 0) ||
		utf8.RuneCountInString(request.ActorID) > 255 {
		return huberrors.NewValidationError("draft", "a tenant, actor, draft and request ID are required")
	}

	return nil
}

func lockDraftActionScope(ctx context.Context, transaction tenantWriteTx, tenantID string) error {
	scope := models.TaxonomyScope{ScopeType: models.TaxonomyScopeTypeDirectory, TenantID: tenantID}
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, taxonomyScopeLockKey(scope)); err != nil {
		return fmt.Errorf("lock draft decision: %w", err)
	}

	return nil
}

func readOwnedDraft(ctx context.Context, reader queryer, tenantID string, draftID uuid.UUID) (*models.TaxonomyDraft, error) {
	draft, err := scanTaxonomyDraft(reader.QueryRow(ctx, taxonomyDraftSelect+` WHERE tenant_id=$1 AND id=$2`, tenantID, draftID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huberrors.NewNotFoundError("taxonomy_draft", "taxonomy draft not found")
	}

	if err != nil {
		return nil, fmt.Errorf("read owned draft: %w", err)
	}

	return draft, nil
}

func readDraftActionReceipt(ctx context.Context, reader queryer, draftID uuid.UUID,
	request models.TaxonomyDraftActionRequest, operation, hash string,
) (*models.TaxonomyDraft, error) {
	var (
		savedID                   uuid.UUID
		savedHash, savedOperation string
	)

	err := reader.QueryRow(ctx, `SELECT draft_id,request_hash,operation FROM taxonomy_draft_requests
  WHERE tenant_id=$1 AND mutation_id=$2`, request.TenantID, request.MutationID).Scan(&savedID, &savedHash, &savedOperation)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errDraftRequestNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("read draft decision receipt: %w", err)
	}

	if savedID != draftID || savedHash != hash || savedOperation != operation {
		return nil, huberrors.NewConflictError("this request ID was used for a different draft decision")
	}

	return readOwnedDraft(ctx, reader, request.TenantID, draftID)
}

func saveDraftActionReceipt(ctx context.Context, transaction tenantWriteTx, draftID uuid.UUID,
	request models.TaxonomyDraftActionRequest, operation, hash string,
) error {
	if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_draft_requests(tenant_id,mutation_id,draft_id,operation,request_hash,actor_id)
  VALUES($1,$2,$3,$4,$5,$6)`, request.TenantID, request.MutationID, draftID, operation, hash, request.ActorID); err != nil {
		return fmt.Errorf("save draft decision receipt: %w", err)
	}

	return nil
}

func lockDraftActionRuns(ctx context.Context, transaction tenantWriteTx, draft *models.TaxonomyDraft) (*models.TaxonomyRun, error) {
	if _, err := lockActiveDirectoryRun(ctx, transaction, draft.TenantID); err != nil {
		return nil, err
	}

	run, err := queryTaxonomyRun(ctx, transaction, taxonomyRunSelect+` FROM taxonomy_runs WHERE tenant_id=$1 AND id=$2 FOR UPDATE`,
		draft.TenantID, draft.RunID)
	if err != nil {
		return nil, fmt.Errorf("lock draft decision target: %w", err)
	}

	if _, err := scanTaxonomyDraft(transaction.QueryRow(ctx, taxonomyDraftSelect+` WHERE tenant_id=$1 AND id=$2 FOR UPDATE`,
		draft.TenantID, draft.ID)); err != nil {
		return nil, fmt.Errorf("lock draft decision metadata: %w", err)
	}

	return run, nil
}

func readDraftRoot(ctx context.Context, reader queryer, run *models.TaxonomyRun) (uuid.UUID, error) {
	var root uuid.UUID
	if err := reader.QueryRow(ctx, `SELECT id FROM taxonomy_nodes WHERE run_id=$1 AND node_type='root' AND removed_at IS NULL`,
		run.ID).Scan(&root); err != nil {
		return uuid.Nil, fmt.Errorf("read draft target root: %w", err)
	}

	return root, nil
}

// DiscardDraft fences unfinished private work while preserving the published tree.
func (r *TaxonomyJobsRepository) DiscardDraft(ctx context.Context, draftID uuid.UUID,
	request models.TaxonomyDraftActionRequest,
) (*models.TaxonomyDraft, error) {
	hash, err := draftActionHash(draftID, request)
	if err != nil {
		return nil, err
	}

	var draft *models.TaxonomyDraft

	err = withTenantWritePoolTx(ctx, r.db, []string{request.TenantID}, func(transaction tenantWriteTx) error {
		var replayed bool

		draft, replayed, err = prepareDraftAction(ctx, transaction, draftID, request, "discard", hash)
		if err != nil || replayed {
			return err
		}

		if draft.State == "applied" {
			return huberrors.NewConflictError("an applied draft cannot be discarded")
		}

		if draft.State == "discarded" {
			return saveDraftActionReceipt(ctx, transaction, draftID, request, "discard", hash)
		}

		if _, err := lockDraftActionRuns(ctx, transaction, draft); err != nil {
			return err
		}

		job, err := scanClassificationJob(transaction.QueryRow(ctx, classificationJobSelect+` WHERE tenant_id=$1 AND id=$2 FOR UPDATE`,
			request.TenantID, draft.JobID))
		if err != nil {
			return fmt.Errorf("lock discarded draft work: %w", err)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_drafts SET state='discarded',updated_at=clock_timestamp()
    WHERE tenant_id=$1 AND id=$2 AND state<>'applied'`, request.TenantID, draft.ID); err != nil {
			return fmt.Errorf("discard private draft: %w", err)
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_runs SET status='canceled',finished_at=clock_timestamp(),updated_at=clock_timestamp()
    WHERE tenant_id=$1 AND id=$2 AND status IN ('pending','running') AND params->>'generation_mode'='draft'
    AND NOT params ? 'generation_published_at'`, request.TenantID, draft.RunID); err != nil {
			return fmt.Errorf("cancel private draft generation: %w", err)
		}

		if job.State == "queued" || job.State == "running" || job.State == "incomplete" {
			if err := setClassificationJobTerminal(ctx, transaction, job, "stale", "draft_discarded"); err != nil {
				return err
			}
		}

		draft, err = readOwnedDraft(ctx, transaction, request.TenantID, draft.ID)
		if err != nil {
			return err
		}

		return saveDraftActionReceipt(ctx, transaction, draftID, request, "discard", hash)
	})
	if err != nil {
		return nil, fmt.Errorf("discard Start over draft: %w", err)
	}

	return draft, nil
}

// Operations have separate limits so exhausting create/apply retries cannot prevent a first Discard.
// Callers hold the dataset publication lock and check this before creating any catch-up snapshot.
func checkDraftReceiptCapacity(ctx context.Context, reader queryer, tenantID string, draftID uuid.UUID, operation string) error {
	var count int
	if err := reader.QueryRow(ctx, `SELECT count(*) FROM(SELECT 1 FROM taxonomy_draft_requests
  WHERE tenant_id=$1 AND draft_id=$2 AND operation=$3 LIMIT $4) bounded`, tenantID, draftID, operation,
		models.TaxonomyDraftMaxRequestReceipts).Scan(&count); err != nil {
		return fmt.Errorf("check draft request receipt capacity: %w", err)
	}

	if count >= models.TaxonomyDraftMaxRequestReceipts {
		return huberrors.NewConflictError("this draft operation reached its request ID limit; retry an existing request ID")
	}

	return nil
}

func draftActionHash(draftID uuid.UUID, request models.TaxonomyDraftActionRequest) (string, error) {
	if err := validateDraftAction(draftID, request); err != nil {
		return "", err
	}

	return curationRequestHash(struct {
		DraftID uuid.UUID
		Request models.TaxonomyDraftActionRequest
	}{draftID, request})
}

// Every decision resolves identical retries before state checks and capacity limits under the same dataset lock.
func prepareDraftAction(ctx context.Context, transaction tenantWriteTx, draftID uuid.UUID,
	request models.TaxonomyDraftActionRequest, operation, hash string,
) (*models.TaxonomyDraft, bool, error) {
	if err := lockDraftActionScope(ctx, transaction, request.TenantID); err != nil {
		return nil, false, err
	}

	previous, err := readDraftActionReceipt(ctx, transaction, draftID, request, operation, hash)
	if err == nil {
		return previous, true, nil
	}

	if !errors.Is(err, errDraftRequestNotFound) {
		return nil, false, err
	}

	draft, err := readOwnedDraft(ctx, transaction, request.TenantID, draftID)
	if err != nil {
		return nil, false, err
	}

	if err := checkDraftReceiptCapacity(ctx, transaction, request.TenantID, draft.ID, operation); err != nil {
		return nil, false, err
	}

	return draft, false, nil
}
