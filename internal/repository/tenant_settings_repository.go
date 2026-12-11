package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// TenantSettingsRepository handles data access for the tenant_settings table.
type TenantSettingsRepository struct {
	db *pgxpool.Pool
}

// NewTenantSettingsRepository creates a new tenant settings repository.
func NewTenantSettingsRepository(db *pgxpool.Pool) *TenantSettingsRepository {
	return &TenantSettingsRepository{db: db}
}

// Get returns the tenant's settings row and found=true, or (nil, false, nil)
// when the tenant has none. The query is always scoped to the given tenant_id,
// so one tenant's settings can never be read under another tenant.
func (r *TenantSettingsRepository) Get(
	ctx context.Context, tenantID string,
) (*models.TenantSettings, bool, error) {
	const query = `
		SELECT tenant_id, settings, updated_at
		FROM tenant_settings
		WHERE tenant_id = $1`

	settings, err := scanTenantSettings(r.db.QueryRow(ctx, query, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("get tenant settings: %w", err)
	}

	return settings, true, nil
}

// Upsert replaces regular enrichment settings and preserves automation when omitted.
func (r *TenantSettingsRepository) Upsert(
	ctx context.Context,
	tenantID string,
	settings models.EnrichmentSettings,
) (*models.TenantSettings, error) {
	return r.replaceSettings(ctx, tenantID, settings, models.OptionalTimestamp{})
}

// CompareAndReplace atomically checks the last observed timestamp, including an absent row.
func (r *TenantSettingsRepository) CompareAndReplace(
	ctx context.Context,
	tenantID string,
	settings models.EnrichmentSettings,
	expected *time.Time,
) (*models.TenantSettings, error) {
	return r.replaceSettings(ctx, tenantID, settings, models.OptionalTimestamp{Present: true, Value: expected})
}

// Patch applies an RFC 7396 JSON Merge Patch to the tenant's settings: keys in
// set are written (a top-level JSONB `||`), keys in removeKeys are deleted
// (`- text[]`), and keys mentioned in neither are left untouched. For a tenant
// with no row yet the set object becomes the initial settings. set and removeKeys
// are disjoint, so the merge-then-remove order does not matter.
func (r *TenantSettingsRepository) Patch(
	ctx context.Context,
	tenantID string,
	set models.EnrichmentSettings,
	removeKeys []string,
) (*models.TenantSettings, error) {
	return r.patchSettings(ctx, tenantID, set, removeKeys, models.OptionalTimestamp{})
}

// CompareAndPatch checks the comparison in the same statement that changes the settings.
func (r *TenantSettingsRepository) CompareAndPatch(
	ctx context.Context,
	tenantID string,
	set models.EnrichmentSettings,
	removeKeys []string,
	expected *time.Time,
) (*models.TenantSettings, error) {
	return r.patchSettings(ctx, tenantID, set, removeKeys, models.OptionalTimestamp{Present: true, Value: expected})
}

func (r *TenantSettingsRepository) replaceSettings(
	ctx context.Context,
	tenantID string,
	settings models.EnrichmentSettings,
	comparison models.OptionalTimestamp,
) (*models.TenantSettings, error) {
	payload, err := json.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("marshal tenant settings: %w", err)
	}
	// An older settings caller does not know the independent opt-in. Omitting its comparison and
	// policy member preserves that member while the regular enrichment settings are replaced.
	const query = `INSERT INTO tenant_settings(tenant_id,settings)
 SELECT $1::text,$2::jsonb WHERE NOT $3::boolean OR $4::timestamptz IS NULL
 OR EXISTS(SELECT 1 FROM tenant_settings WHERE tenant_id=$1)
 ON CONFLICT(tenant_id) DO UPDATE SET settings=EXCLUDED.settings ||
 CASE WHEN NOT $3::boolean AND NOT (EXCLUDED.settings ? 'taxonomy_automation_enabled')
 AND tenant_settings.settings ? 'taxonomy_automation_enabled'
 THEN jsonb_build_object('taxonomy_automation_enabled',tenant_settings.settings->'taxonomy_automation_enabled')
 ELSE '{}'::jsonb END,updated_at=GREATEST(clock_timestamp(), tenant_settings.updated_at + interval '1 microsecond')
 WHERE NOT $3::boolean OR tenant_settings.updated_at IS NOT DISTINCT FROM $4::timestamptz
 RETURNING tenant_id,settings,updated_at`

	return r.writeSettings(ctx, tenantID, query, payload, comparison.Present, comparison.Value)
}

func (r *TenantSettingsRepository) patchSettings(
	ctx context.Context,
	tenantID string,
	set models.EnrichmentSettings,
	removeKeys []string,
	comparison models.OptionalTimestamp,
) (*models.TenantSettings, error) {
	payload, err := json.Marshal(set)
	if err != nil {
		return nil, fmt.Errorf("marshal tenant settings patch: %w", err)
	}

	if removeKeys == nil {
		removeKeys = []string{}
	}

	const query = `INSERT INTO tenant_settings(tenant_id,settings)
 SELECT $1::text,$2::jsonb WHERE NOT $4::boolean OR $5::timestamptz IS NULL
 OR EXISTS(SELECT 1 FROM tenant_settings WHERE tenant_id=$1)
 ON CONFLICT(tenant_id) DO UPDATE SET settings=(tenant_settings.settings || EXCLUDED.settings)-$3::text[],
 updated_at=GREATEST(clock_timestamp(), tenant_settings.updated_at + interval '1 microsecond')
 WHERE NOT $4::boolean OR tenant_settings.updated_at IS NOT DISTINCT FROM $5::timestamptz
 RETURNING tenant_id,settings,updated_at`

	return r.writeSettings(ctx, tenantID, query, payload, removeKeys, comparison.Present, comparison.Value)
}

// writeSettings runs a settings write (an INSERT ... ON CONFLICT ... RETURNING with
// $1 = tenant_id, $2 = the settings JSONB, and any extraArgs as $3, $4, …) inside
// the shared tenant write lock for that tenant. The lock serializes the write
// against a tenant data purge (a purge in progress yields a retryable
// *huberrors.TenantWriteConflictError before any write happens), and the
// tenant-scoped statement only ever touches this tenant's row, so a write can
// never affect another tenant's settings.
func (r *TenantSettingsRepository) writeSettings(
	ctx context.Context, tenantID, query string, payload []byte, extraArgs ...any,
) (*models.TenantSettings, error) {
	var result *models.TenantSettings

	// $1 = tenant_id, $2 = settings JSONB; any extraArgs follow as $3, $4, …
	args := append([]any{tenantID, json.RawMessage(payload)}, extraArgs...)

	err := withTenantWritePoolTx(ctx, r.db, []string{tenantID}, func(dbTx tenantWriteTx) error {
		stored, scanErr := scanTenantSettings(dbTx.QueryRow(ctx, query, args...))
		if errors.Is(scanErr, pgx.ErrNoRows) {
			return huberrors.NewConflictError("Topic automation changed; reload the current policy before retrying")
		}

		if scanErr != nil {
			return fmt.Errorf("write tenant settings: %w", scanErr)
		}

		result = stored

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// scanTenantSettings maps a (tenant_id, settings, updated_at) row into the typed model,
// decoding the JSONB settings column into EnrichmentSettings. The raw Scan error
// (including pgx.ErrNoRows) is returned unwrapped so callers can match on it;
// callers add operation context.
func scanTenantSettings(row pgx.Row) (*models.TenantSettings, error) {
	var (
		settings models.TenantSettings
		raw      []byte
	)

	if err := row.Scan(&settings.TenantID, &raw, &settings.UpdatedAt); err != nil {
		return nil, err //nolint:wrapcheck // raw error preserved for pgx.ErrNoRows detection; callers wrap
	}

	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &settings.Settings); err != nil {
			return nil, fmt.Errorf("decode tenant settings json: %w", err)
		}
	}

	return &settings, nil
}
