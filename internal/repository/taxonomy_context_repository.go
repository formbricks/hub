package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

const taxonomyContextSelect = `SELECT tenant_id,configuration_revision,graph_id,graph_revision,document,content_hash,updated_at
	FROM taxonomy_applied_contexts WHERE tenant_id=$1`

func scanTaxonomyContext(row pgx.Row) (*models.TaxonomyAppliedContext, error) {
	var (
		context  models.TaxonomyAppliedContext
		document []byte
	)
	if err := row.Scan(&context.TenantID, &context.ConfigurationRevision, &context.GraphID, &context.GraphRevision,
		&document, &context.ContentHash, &context.UpdatedAt); err != nil {
		return nil, fmt.Errorf("scan applied taxonomy context: %w", err)
	}

	if err := json.Unmarshal(document, &context.Document); err != nil {
		return nil, fmt.Errorf("decode applied taxonomy context: %w", err)
	}

	return &context, nil
}

// GetAppliedContext returns one tenant-scoped snapshot without consulting desired delivery state.
func (r *TaxonomyRepository) GetAppliedContext(ctx context.Context, tenantID string) (*models.TaxonomyAppliedContext, error) {
	value, err := scanTaxonomyContext(r.db.QueryRow(ctx, taxonomyContextSelect, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return models.EmptyTaxonomyContext(tenantID), nil
	}

	if err != nil {
		return nil, fmt.Errorf("read applied taxonomy context: %w", err)
	}

	return value, nil
}

// ApplyContext shares the directory publication lock with edits and jobs. Desired-but-undelivered
// context is deliberately absent from Hub: every consumer reads the last complete applied snapshot.
func (r *TaxonomyRepository) ApplyContext(
	ctx context.Context, input models.ApplyTaxonomyContextRequest,
) (*models.TaxonomyAppliedContext, error) {
	payload, hash, err := input.Document.CanonicalContent()
	if err != nil {
		return nil, fmt.Errorf("validate applied taxonomy context: %w", err)
	}

	var result *models.TaxonomyAppliedContext

	err = withTenantWritePoolTx(ctx, r.db, []string{input.TenantID}, func(transaction tenantWriteTx) error {
		var erased bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM taxonomy_context_erasure_fences WHERE tenant_id=$1)`,
			input.TenantID).Scan(&erased); err != nil {
			return fmt.Errorf("read context erasure fence: %w", err)
		}

		if erased {
			return huberrors.NewConflictError("this dataset context namespace was deprovisioned")
		}

		scope := models.TaxonomyScope{TenantID: input.TenantID, ScopeType: models.TaxonomyScopeTypeDirectory}
		if _, lockErr := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,
			taxonomyScopeLockKey(scope)); lockErr != nil {
			return fmt.Errorf("lock context publication scope: %w", lockErr)
		}

		current, readErr := scanTaxonomyContext(transaction.QueryRow(ctx, taxonomyContextSelect+` FOR UPDATE`, input.TenantID))
		if readErr != nil && !errors.Is(readErr, pgx.ErrNoRows) {
			return fmt.Errorf("read context revision: %w", readErr)
		}

		if current != nil {
			if input.ConfigurationRevision < current.ConfigurationRevision ||
				(*current.GraphID == input.GraphID && input.GraphRevision < current.GraphRevision) {
				return huberrors.NewConflictError("the applied context configuration is newer than this delivery")
			}

			if *current.GraphID == input.GraphID && current.GraphRevision == input.GraphRevision && current.ContentHash != hash {
				return huberrors.NewConflictError("an applied graph revision cannot be replaced with different content")
			}

			if input.ConfigurationRevision == current.ConfigurationRevision {
				if *current.GraphID != input.GraphID || current.GraphRevision != input.GraphRevision || current.ContentHash != hash {
					return huberrors.NewConflictError("the context configuration revision was reused with different content")
				}

				result = current

				return nil
			}
		}

		result, readErr = scanTaxonomyContext(transaction.QueryRow(ctx, `INSERT INTO taxonomy_applied_contexts
			(tenant_id,configuration_revision,graph_id,graph_revision,document,content_hash)
			VALUES ($1,$2,$3,$4,$5::jsonb,$6) ON CONFLICT (tenant_id) DO UPDATE SET
			configuration_revision=EXCLUDED.configuration_revision,graph_id=EXCLUDED.graph_id,
			graph_revision=EXCLUDED.graph_revision,document=EXCLUDED.document,content_hash=EXCLUDED.content_hash,updated_at=NOW()
			RETURNING tenant_id,configuration_revision,graph_id,graph_revision,document,content_hash,updated_at`,
			input.TenantID, input.ConfigurationRevision, input.GraphID, input.GraphRevision, payload, hash))

		return readErr
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}
