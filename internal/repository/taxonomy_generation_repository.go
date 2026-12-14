package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// CreateInitialGeneration freezes originals before a new directory tree becomes visible.
func (r *TaxonomyJobsRepository) CreateInitialGeneration(ctx context.Context,
	input models.InitialTaxonomyGenerationInput,
) (*models.TaxonomyJob, bool, error) {
	tenantID, actorID, minimumAnswerCount := input.TenantID, input.ActorID, input.MinimumAnswerCount
	if tenantID == "" || strings.TrimSpace(tenantID) != tenantID || !utf8.ValidString(tenantID) ||
		utf8.RuneCountInString(tenantID) > models.TaxonomyClassifyIdentityChars || strings.ContainsRune(tenantID, 0) ||
		strings.TrimSpace(actorID) == "" || !utf8.ValidString(actorID) || strings.ContainsRune(actorID, 0) ||
		utf8.RuneCountInString(actorID) > models.TaxonomyClassifyIdentityChars || minimumAnswerCount < 1 {
		return nil, false, huberrors.NewValidationError("generation", "a tenant, actor and positive original-answer threshold are required")
	}

	label := "All feedback"
	if input.FieldLabel != nil && strings.TrimSpace(*input.FieldLabel) != "" {
		label = strings.TrimSpace(*input.FieldLabel)
	}

	if !utf8.ValidString(label) || strings.ContainsRune(label, 0) || utf8.RuneCountInString(label) > models.TaxonomyGenerationFieldLabelChars {
		return nil, false, huberrors.NewValidationError("field_label", "a valid field label of at most 2048 characters is required")
	}

	var result *models.TaxonomyJob

	created := false

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(transaction tenantWriteTx) error {
		scope := models.TaxonomyScope{ScopeType: models.TaxonomyScopeTypeDirectory, TenantID: tenantID}
		if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, taxonomyScopeLockKey(scope)); err != nil {
			return fmt.Errorf("lock initial generation scope: %w", err)
		}

		var active bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_active_runs WHERE tenant_id=$1
 AND scope_type='directory' AND source_type='' AND source_id='' AND field_id='')`, tenantID).Scan(&active); err != nil {
			return fmt.Errorf("check initial generation publication: %w", err)
		}

		if active {
			return huberrors.NewConflictError("a live topic tree already exists; use Start over to review a replacement")
		}

		existing, err := readOpenTaxonomyJob(ctx, transaction, tenantID, "initial")
		if err == nil {
			current := true

			if existing.State == "incomplete" {
				run, lockErr := lockInitialGenerationRun(ctx, transaction, existing)
				if lockErr != nil {
					return lockErr
				}

				current, err = reviewTaxonomyJobSnapshot(ctx, transaction, existing, run)
				if err != nil {
					return err
				}
			}

			if current {
				result = existing

				return nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("find open initial generation: %w", err)
		}

		runID, rootID := uuid.New(), uuid.New()
		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_runs
 (id,tenant_id,scope_type,source_type,source_id,field_id,field_label,status,params,record_count,embedding_count)
 VALUES($1,$2,'directory','','','',$3,'running','{"generation_mode":"initial"}'::jsonb,0,0)`, runID, tenantID, label); err != nil {
			return fmt.Errorf("create hidden initial generation: %w", err)
		}

		run, err := queryTaxonomyRun(ctx, transaction, taxonomyRunSelect+`
 FROM taxonomy_runs WHERE id=$1 AND tenant_id=$2`, runID, tenantID)
		if err != nil {
			return fmt.Errorf("read hidden initial generation: %w", err)
		}

		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_nodes
 (id,run_id,node_type,label,original_label,level,sort_order) VALUES($1,$2,'root','Topics','Topics',0,0)`, rootID, runID); err != nil {
			return fmt.Errorf("create hidden initial root: %w", err)
		}

		applied, err := scanTaxonomyContext(transaction.QueryRow(ctx, taxonomyContextSelect, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			applied = models.EmptyTaxonomyContext(tenantID)
		} else if err != nil {
			return fmt.Errorf("read initial applied context: %w", err)
		}

		result, err = r.createTaxonomyHistoryJob(ctx, transaction, run, taxonomyHistoryJobInput{
			treeID: rootID, kind: "initial", actorID: actorID, applied: applied,
		})
		if err != nil {
			return err
		}

		if result.RecordCount < int64(minimumAnswerCount) {
			return huberrors.NewValidationError("generation", fmt.Sprintf(
				"at least %d eligible original answers are required; found %d", minimumAnswerCount, result.RecordCount))
		}

		if _, err := transaction.Exec(ctx, `UPDATE taxonomy_runs SET record_count=$3,
 embedding_count=(SELECT count(e.feedback_record_id) FROM taxonomy_classification_inputs input
 JOIN embeddings e ON e.feedback_record_id=input.feedback_record_id AND e.model=$5
 WHERE input.tenant_id=$2 AND input.job_id=$4),
 params=params||jsonb_build_object('classification_job_id',$4::text) WHERE id=$1 AND tenant_id=$2`,
			runID, tenantID, result.RecordCount, result.ID.String(), input.EmbeddingModel); err != nil {
			return fmt.Errorf("record initial generation snapshot: %w", err)
		}

		created = true

		return nil
	})
	if err != nil {
		return nil, false, fmt.Errorf("admit initial taxonomy generation: %w", err)
	}

	return result, created, nil
}

func isPrivateTaxonomyGeneration(run *models.TaxonomyRun) (bool, error) {
	if len(run.Params) == 0 {
		return false, nil
	}

	var publication struct {
		Mode        string  `json:"generation_mode"`
		PublishedAt *string `json:"generation_published_at"`
	}
	if err := json.Unmarshal(run.Params, &publication); err != nil {
		return false, fmt.Errorf("read taxonomy generation publication marker: %w", err)
	}

	return publication.Mode != "" && publication.PublishedAt == nil, nil
}
