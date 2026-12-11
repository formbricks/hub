package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// The scope lock serializes publication with edits. The saved base also rejects computation
// dispatched before an edit; serialization alone would still let that result erase the edit.
type taxonomyPublicationBase struct {
	RunID    uuid.UUID `json:"run_id"`
	Revision int64     `json:"revision"`
}

func readTaxonomyPublicationBase(
	ctx context.Context, transaction tenantWriteTx, scope models.TaxonomyScope,
) (taxonomyPublicationBase, error) {
	var base taxonomyPublicationBase

	err := transaction.QueryRow(ctx, `SELECT active.run_id, run.curation_revision
		FROM taxonomy_active_runs active JOIN taxonomy_runs run ON run.id = active.run_id AND run.tenant_id = active.tenant_id
		WHERE active.tenant_id = $1 AND active.scope_type = $2 AND active.source_type = $3
		AND active.source_id = $4 AND active.field_id = $5`,
		scope.TenantID, taxonomyScopeType(scope), scope.SourceType, scope.SourceID, scope.FieldID).Scan(&base.RunID, &base.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return base, nil
	}

	if err != nil {
		return base, fmt.Errorf("read taxonomy publication base: %w", err)
	}

	return base, nil
}

func withTaxonomyPublicationBase(ctx context.Context, transaction tenantWriteTx, params CreateTaxonomyRunParams) (json.RawMessage, error) {
	base, err := readTaxonomyPublicationBase(ctx, transaction, params.TaxonomyScope)
	if err != nil {
		return nil, err
	}

	values := map[string]json.RawMessage{}
	if len(params.Params) > 0 {
		if err := json.Unmarshal(params.Params, &values); err != nil {
			return nil, fmt.Errorf("decode taxonomy run parameters: %w", err)
		}
	}

	if values == nil {
		values = map[string]json.RawMessage{}
	}

	encodedBase, err := json.Marshal(base)
	if err != nil {
		return nil, fmt.Errorf("encode taxonomy publication base: %w", err)
	}

	values["curation_base"] = encodedBase

	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("encode taxonomy run parameters: %w", err)
	}

	return encoded, nil
}

func lockTaxonomyPublicationScope(ctx context.Context, transaction tenantWriteTx, runID uuid.UUID, tenantID string) error {
	var scope models.TaxonomyScope

	err := transaction.QueryRow(ctx, `SELECT tenant_id, scope_type, source_type, source_id, field_id
		FROM taxonomy_runs WHERE id = $1 AND tenant_id = $2`, runID, tenantID).
		Scan(&scope.TenantID, &scope.ScopeType, &scope.SourceType, &scope.SourceID, &scope.FieldID)
	if errors.Is(err, pgx.ErrNoRows) {
		return huberrors.NewNotFoundError("taxonomy_run", "taxonomy run not found")
	}

	if err != nil {
		return fmt.Errorf("read taxonomy publication scope: %w", err)
	}

	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, taxonomyScopeLockKey(scope)); err != nil {
		return fmt.Errorf("lock taxonomy publication scope: %w", err)
	}

	return nil
}

var errTaxonomyPublicationBaseStale = errors.New("the live topic tree changed after dispatch; rebuild against its current revision")

func requireCurrentTaxonomyPublicationBase(ctx context.Context, transaction tenantWriteTx, run *models.TaxonomyRun) error {
	var params struct {
		Base *taxonomyPublicationBase `json:"curation_base"`
	}
	if err := json.Unmarshal(run.Params, &params); err != nil {
		return fmt.Errorf("decode taxonomy publication base: %w", err)
	}

	current, err := readTaxonomyPublicationBase(ctx, transaction, models.TaxonomyScope{
		TenantID: run.TenantID, ScopeType: run.ScopeType, SourceType: run.SourceType, SourceID: run.SourceID, FieldID: run.FieldID,
	})
	if err != nil {
		return err
	}
	// Old in-flight jobs can finish an initial tree. They cannot prove that an existing live
	// tree is unchanged, so require a new dispatch rather than risking acknowledged curation.
	if (params.Base == nil && current.RunID != uuid.Nil) || (params.Base != nil && *params.Base != current) {
		return errTaxonomyPublicationBaseStale
	}

	return nil
}
