-- +goose Up
-- Dataset IDs identify one context-delivery lifetime. Keep only the retired identity so a delayed
-- sender cannot recreate organization-owned business content after tenant deprovisioning.
CREATE TABLE IF NOT EXISTS taxonomy_context_erasure_fences (
    tenant_id varchar(255) PRIMARY KEY CHECK (length(tenant_id) > 0),
    erased_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

-- +goose Down
DROP TABLE IF EXISTS taxonomy_context_erasure_fences;
