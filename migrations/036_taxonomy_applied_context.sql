-- +goose Up
CREATE TABLE IF NOT EXISTS taxonomy_applied_contexts (
    tenant_id varchar(255) PRIMARY KEY CHECK (length(tenant_id)>0),
    configuration_revision bigint NOT NULL CHECK (configuration_revision BETWEEN 1 AND 2147483647),
    graph_id varchar(255) NOT NULL CHECK (length(graph_id)>0),
    graph_revision bigint NOT NULL CHECK (graph_revision BETWEEN 1 AND 2147483647),
    document jsonb NOT NULL CHECK (jsonb_typeof(document)='object' AND octet_length(document::text)<=1048576),
    content_hash char(64) NOT NULL CHECK (content_hash ~ '^[a-f0-9]{64}$'),
    updated_at timestamptz NOT NULL DEFAULT NOW()
);

-- +goose Down
DROP TABLE IF EXISTS taxonomy_applied_contexts;
