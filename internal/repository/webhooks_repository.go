package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/formbricks/hub/internal/datatypes"
	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// WebhooksRepository handles data access for webhooks.
type WebhooksRepository struct {
	db *pgxpool.Pool
}

// NewWebhooksRepository creates a new webhooks repository.
func NewWebhooksRepository(db *pgxpool.Pool) *WebhooksRepository {
	return &WebhooksRepository{db: db}
}

// Create inserts a new webhook.
func (r *WebhooksRepository) Create(ctx context.Context, req *models.CreateWebhookRequest) (*models.Webhook, error) {
	if req == nil {
		return nil, huberrors.NewValidationError("request", "request is required")
	}

	if req.TenantID == nil || strings.TrimSpace(*req.TenantID) == "" {
		return nil, huberrors.NewValidationError("tenant_id", "tenant_id is required")
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	var eventTypes []string
	if len(req.EventTypes) > 0 {
		eventTypes = make([]string, len(req.EventTypes))
		for i, et := range req.EventTypes {
			eventTypes[i] = et.String()
		}
	}

	// The tenant is known up front, so gate the insert on the shared tenant
	// write lock in a single statement (held for this statement's implicit
	// transaction): one round trip, same isolation against a tenant data purge.
	// Zero rows means the lock was refused (purge in progress).
	const lockKeyParam = 6 // $6, after the 5 inserted columns

	query := `
		INSERT INTO webhooks (
			url, signing_key, enabled, tenant_id, event_types
		)
		SELECT $1, $2, $3, $4, $5
		WHERE ` + tenantWriteLockGate(lockKeyParam) + `
		RETURNING id, url, signing_key, enabled, tenant_id, created_at, updated_at, event_types
	`

	var (
		webhook      models.Webhook
		dbEventTypes []string
	)

	err := r.db.QueryRow(ctx, query,
		req.URL, req.SigningKey, enabled, req.TenantID, eventTypes, TenantWriteLockKey(*req.TenantID),
	).Scan(
		&webhook.ID, &webhook.URL, &webhook.SigningKey, &webhook.Enabled,
		&webhook.TenantID, &webhook.CreatedAt, &webhook.UpdatedAt, &dbEventTypes,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, huberrors.NewTenantWriteConflictError("tenant data purge in progress for this tenant; retry later")
		}

		return nil, fmt.Errorf("failed to create webhook: %w", err)
	}

	webhook.EventTypes, err = parseDBEventTypes(dbEventTypes)
	if err != nil {
		return nil, err
	}

	return &webhook, nil
}

// resolveWebhookTenant reads the tenant boundary of a webhook inside the
// current transaction so the caller can acquire the tenant write lock before
// mutating. Webhook tenant_id is mutable (and NULL on legacy rows), so the
// subsequent mutation must stay scoped to this resolved value; zero affected
// rows then means the webhook moved tenants concurrently.
func resolveWebhookTenant(ctx context.Context, querier queryer, id uuid.UUID) (*string, error) {
	var tenantID *string

	err := querier.QueryRow(ctx, `SELECT tenant_id FROM webhooks WHERE id = $1`, id).Scan(&tenantID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, huberrors.NewNotFoundError("webhook", "webhook not found")
		}

		return nil, fmt.Errorf("resolve webhook tenant: %w", err)
	}

	return tenantID, nil
}

// GetByID retrieves a single webhook by ID.
func (r *WebhooksRepository) GetByID(ctx context.Context, id uuid.UUID) (*models.Webhook, error) {
	query := `
		SELECT id, url, signing_key, enabled, tenant_id, created_at, updated_at, event_types, disabled_reason, disabled_at
		FROM webhooks
		WHERE id = $1
	`

	var (
		webhook      models.Webhook
		dbEventTypes []string
	)

	err := r.db.QueryRow(ctx, query, id).Scan(
		&webhook.ID, &webhook.URL, &webhook.SigningKey, &webhook.Enabled,
		&webhook.TenantID, &webhook.CreatedAt, &webhook.UpdatedAt, &dbEventTypes,
		&webhook.DisabledReason, &webhook.DisabledAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, huberrors.NewNotFoundError("webhook", "webhook not found")
		}

		return nil, fmt.Errorf("failed to get webhook: %w", err)
	}

	webhook.EventTypes, err = parseDBEventTypes(dbEventTypes)
	if err != nil {
		return nil, err
	}

	return &webhook, nil
}

// buildWebhookFilterConditions builds WHERE clause conditions and arguments from filters.
func buildWebhookFilterConditions(filters *models.ListWebhooksFilters) (whereClause string, args []any) {
	var conditions []string

	if filters.Enabled != nil {
		conditions = append(conditions, fmt.Sprintf("enabled = $%d", len(args)+1))
		args = append(args, *filters.Enabled)
	}

	if filters.TenantID != nil {
		conditions = append(conditions, fmt.Sprintf("tenant_id = $%d", len(args)+1))
		args = append(args, *filters.TenantID)
	}

	if len(conditions) > 0 {
		whereClause = " WHERE " + strings.Join(conditions, " AND ")
	}

	return whereClause, args
}

const webhooksListSelect = `
		SELECT id, url, signing_key, enabled, tenant_id, created_at, updated_at, event_types, disabled_reason, disabled_at
		FROM webhooks
	`

// List retrieves webhooks with optional filters.
// Fetches limit+1 as sentinel to determine hasMore; returns trimmed slice and hasMore.
func (r *WebhooksRepository) List(ctx context.Context, filters *models.ListWebhooksFilters) ([]models.Webhook, bool, error) {
	query := webhooksListSelect

	whereClause, args := buildWebhookFilterConditions(filters)
	query += whereClause
	argCount := len(args) + 1

	query += " ORDER BY created_at DESC, id ASC"

	limit := filters.Limit
	if limit <= 0 {
		limit = 100
	}

	query += fmt.Sprintf(" LIMIT $%d", argCount)

	args = append(args, limit+1)

	webhooks, err := r.fetchWebhooks(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}

	hasMore := len(webhooks) > limit
	if hasMore {
		webhooks = webhooks[:limit]
	}

	return webhooks, hasMore, nil
}

// buildWebhookListAfterCursorQuery renders the keyset page query and args for webhooks. Split out
// from ListAfterCursor so unit tests can pin its SQL without a database.
func buildWebhookListAfterCursorQuery(
	filters *models.ListWebhooksFilters, cursorCreatedAt time.Time, cursorID uuid.UUID,
) (string, []any, int) {
	query := webhooksListSelect

	whereClause, args := buildWebhookFilterConditions(filters)

	// The webhooks listing has a fixed created_at DESC, id ASC order, matching
	// idx_webhooks_tenant_created_at_id. Sharing listOrdering keeps its descending keyset predicate
	// index-sargable and identical to the feedback-records listing (ENG-4047).
	ordering := listOrdering{column: colCreatedAt, desc: true}

	argTime := len(args) + 1

	argID := len(args) + 2 //nolint:mnd // second keyset param
	keyset := ordering.keysetPredicate(argTime, argID)

	if whereClause != "" {
		query += whereClause + " AND " + keyset
	} else {
		query += " WHERE " + keyset
	}

	args = append(args, cursorCreatedAt, cursorID)
	argCount := len(args) + 1

	query += ordering.orderByClause()

	limit := filters.Limit
	if limit <= 0 {
		limit = 100
	}

	query += fmt.Sprintf(" LIMIT $%d", argCount)

	args = append(args, limit+1)

	return query, args, limit
}

// ListAfterCursor retrieves webhooks after the given keyset cursor (created_at, id).
// Order is created_at DESC, id ASC. The cursor represents the last row of the previous page.
// Fetches limit+1 as sentinel to determine hasMore; returns trimmed slice and hasMore.
func (r *WebhooksRepository) ListAfterCursor(
	ctx context.Context, filters *models.ListWebhooksFilters, cursorCreatedAt time.Time, cursorID uuid.UUID,
) ([]models.Webhook, bool, error) {
	query, args, limit := buildWebhookListAfterCursorQuery(filters, cursorCreatedAt, cursorID)

	webhooks, err := r.fetchWebhooks(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}

	hasMore := len(webhooks) > limit
	if hasMore {
		webhooks = webhooks[:limit]
	}

	return webhooks, hasMore, nil
}

// Count returns the total count of webhooks matching the filters.
func (r *WebhooksRepository) Count(ctx context.Context, filters *models.ListWebhooksFilters) (int64, error) {
	query := `SELECT COUNT(*) FROM webhooks`

	whereClause, args := buildWebhookFilterConditions(filters)
	query += whereClause

	var count int64

	err := r.db.QueryRow(ctx, query, args...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count webhooks: %w", err)
	}

	return count, nil
}

// Update updates an existing webhook.
func (r *WebhooksRepository) Update(ctx context.Context, id uuid.UUID, req *models.UpdateWebhookRequest) (*models.Webhook, error) {
	var (
		updates []string
		args    []any
	)

	argCount := 1

	if req.URL != nil {
		updates = append(updates, fmt.Sprintf("url = $%d", argCount))
		args = append(args, *req.URL)
		argCount++
	}

	if req.SigningKey != nil {
		updates = append(updates, fmt.Sprintf("signing_key = $%d", argCount))
		args = append(args, *req.SigningKey)
		argCount++
	}

	if req.Enabled != nil {
		updates = append(updates, fmt.Sprintf("enabled = $%d", argCount))
		args = append(args, *req.Enabled)
		argCount++
		// Re-enabling clears disabled state (read-only fields set by the system)
		if *req.Enabled {
			updates = append(updates, "disabled_reason = NULL", "disabled_at = NULL")
		}
	}

	if req.TenantID != nil {
		updates = append(updates, fmt.Sprintf("tenant_id = $%d", argCount))
		args = append(args, *req.TenantID)
		argCount++
	}

	if req.EventTypes != nil {
		eventTypes := make([]string, len(*req.EventTypes))
		for i, et := range *req.EventTypes {
			eventTypes[i] = et.String()
		}

		updates = append(updates, fmt.Sprintf("event_types = $%d", argCount))
		args = append(args, eventTypes)
		argCount++
	}

	if req.DisabledReason != nil {
		updates = append(updates, fmt.Sprintf("disabled_reason = $%d", argCount))
		args = append(args, *req.DisabledReason)
		argCount++
	}

	if req.DisabledAt != nil {
		updates = append(updates, fmt.Sprintf("disabled_at = $%d", argCount))
		args = append(args, *req.DisabledAt)
		argCount++
	}

	if len(updates) == 0 {
		return r.GetByID(ctx, id)
	}

	updates = append(updates, fmt.Sprintf("updated_at = $%d", argCount))
	args = append(args, time.Now())
	argCount++

	args = append(args, id)

	// The resolved tenant boundary is appended inside the transaction below.
	// IS NOT DISTINCT FROM keeps the predicate correct for legacy NULL-tenant rows.
	query := fmt.Sprintf(`
		UPDATE webhooks
		SET %s
		WHERE id = $%d AND tenant_id IS NOT DISTINCT FROM $%d
		RETURNING id, url, signing_key, enabled, tenant_id, created_at, updated_at, event_types, disabled_reason, disabled_at
	`, strings.Join(updates, ", "), argCount, argCount+1)

	var (
		webhook      models.Webhook
		dbEventTypes []string
	)

	err := withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		currentTenantID, err := resolveWebhookTenant(ctx, dbTx, id)
		if err != nil {
			return err
		}

		// Lock the current tenant and, for tenant-changing updates, the target
		// tenant as well, so the webhook cannot move into or out of a tenant
		// that is being purged.
		var lockTenants []string
		if currentTenantID != nil {
			lockTenants = append(lockTenants, *currentTenantID)
		}

		if req.TenantID != nil {
			lockTenants = append(lockTenants, *req.TenantID)
		}

		if err := tryLockTenantsShared(ctx, dbTx, lockTenants); err != nil {
			return err
		}

		err = dbTx.QueryRow(ctx, query, append(args, currentTenantID)...).Scan(
			&webhook.ID, &webhook.URL, &webhook.SigningKey, &webhook.Enabled,
			&webhook.TenantID, &webhook.CreatedAt, &webhook.UpdatedAt, &dbEventTypes,
			&webhook.DisabledReason, &webhook.DisabledAt,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return huberrors.NewTenantWriteConflictError("webhook was modified concurrently; retry later")
			}

			return fmt.Errorf("failed to update webhook: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	webhook.EventTypes, err = parseDBEventTypes(dbEventTypes)
	if err != nil {
		return nil, err
	}

	return &webhook, nil
}

// Delete removes a webhook and returns the deleted tenant boundary for side effects.
func (r *WebhooksRepository) Delete(ctx context.Context, id uuid.UUID) (*models.DeletedWebhook, error) {
	query := `
		DELETE FROM webhooks
		WHERE id = $1 AND tenant_id IS NOT DISTINCT FROM $2
		RETURNING id, tenant_id
	`

	var webhook models.DeletedWebhook

	err := withTenantWritePoolTx(ctx, r.db, nil, func(dbTx tenantWriteTx) error {
		currentTenantID, err := resolveWebhookTenant(ctx, dbTx, id)
		if err != nil {
			return err
		}

		if currentTenantID != nil {
			if err := tryLockTenantsShared(ctx, dbTx, []string{*currentTenantID}); err != nil {
				return err
			}
		}

		err = dbTx.QueryRow(ctx, query, id, currentTenantID).Scan(&webhook.ID, &webhook.TenantID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return huberrors.NewTenantWriteConflictError("webhook was modified concurrently; retry later")
			}

			return fmt.Errorf("failed to delete webhook: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &webhook, nil
}

// parseDBEventTypes converts a DB string slice to []datatypes.EventType. Returns (nil, nil) for nil input.
func parseDBEventTypes(ss []string) ([]datatypes.EventType, error) {
	if ss == nil {
		return nil, nil
	}

	out := make([]datatypes.EventType, 0, len(ss))
	for _, s := range ss {
		et, ok := datatypes.ParseEventType(s)
		if !ok {
			return nil, fmt.Errorf("%w: %s", datatypes.ErrInvalidEventType, s)
		}

		out = append(out, et)
	}

	return out, nil
}

const listEnabledForEventTypeSelect = `
			SELECT id, url, signing_key, enabled, tenant_id, created_at, updated_at, event_types, disabled_reason, disabled_at
			FROM webhooks
		WHERE enabled = true
		AND (event_types IS NULL OR event_types = '{}' OR event_types @> ARRAY[$1]::VARCHAR(64)[])
	`

// ListEnabledForEventTypeAndTenant retrieves enabled webhooks for an event type and tenant boundary.
// Webhooks match only the same tenant. A missing tenantID matches nothing.
func (r *WebhooksRepository) ListEnabledForEventTypeAndTenant(
	ctx context.Context, eventType string, tenantID *string,
) ([]models.Webhook, error) {
	query, args := listEnabledForEventTypeAndTenantQuery(eventType, tenantID)

	webhooks, err := r.fetchWebhooks(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list enabled webhooks for event type and tenant: %w", err)
	}

	return webhooks, nil
}

func listEnabledForEventTypeAndTenantQuery(eventType string, tenantID *string) (string, []any) {
	query := listEnabledForEventTypeSelect
	args := []any{eventType}

	if tenantID == nil {
		query += ` AND FALSE`
	} else {
		query += ` AND tenant_id = $2`

		args = append(args, *tenantID)
	}

	query += ` ORDER BY id`

	return query, args
}

// fetchWebhooks executes the given query and scans rows into Webhook slices.
func (r *WebhooksRepository) fetchWebhooks(ctx context.Context, query string, args ...any) ([]models.Webhook, error) {
	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list webhooks: %w", err)
	}
	defer rows.Close()

	webhooks := []models.Webhook{}

	for rows.Next() {
		var (
			webhook      models.Webhook
			dbEventTypes []string
		)

		err := rows.Scan(
			&webhook.ID, &webhook.URL, &webhook.SigningKey, &webhook.Enabled,
			&webhook.TenantID, &webhook.CreatedAt, &webhook.UpdatedAt, &dbEventTypes,
			&webhook.DisabledReason, &webhook.DisabledAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan webhook: %w", err)
		}

		webhook.EventTypes, err = parseDBEventTypes(dbEventTypes)
		if err != nil {
			return nil, err
		}

		webhooks = append(webhooks, webhook)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating webhooks: %w", err)
	}

	return webhooks, nil
}
