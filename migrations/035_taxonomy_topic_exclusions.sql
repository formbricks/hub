-- +goose Up
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_runs ADD COLUMN IF NOT EXISTS exclusions_adopted_at TIMESTAMPTZ;
-- Rejected vocabulary belongs to this tree lifetime, including hidden merged source identities.
CREATE TABLE taxonomy_topic_exclusions (
  tenant_id VARCHAR(255) NOT NULL,
  run_id UUID NOT NULL,
  topic_id UUID NOT NULL,
  label TEXT NOT NULL,
  label_hash CHAR(64) NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (run_id, topic_id, label_hash),
  FOREIGN KEY (run_id, tenant_id) REFERENCES taxonomy_runs(id, tenant_id) ON DELETE CASCADE,
  FOREIGN KEY (topic_id, run_id) REFERENCES taxonomy_nodes(id, run_id) ON DELETE CASCADE,
  CONSTRAINT taxonomy_topic_exclusions_tenant_required CHECK (btrim(tenant_id) <> ''),
  CONSTRAINT taxonomy_topic_exclusions_label_bounded CHECK (btrim(label) <> '' AND octet_length(label) <= 32768),
  CONSTRAINT taxonomy_topic_exclusions_hash_valid CHECK (label_hash ~ '^[0-9a-f]{64}$')
);
CREATE INDEX taxonomy_topic_exclusions_label_idx ON taxonomy_topic_exclusions(run_id, label_hash);

-- Previous workers can still record a removal after a new worker adopted its history. Invalidate
-- the lazy adoption marker in PostgreSQL so that write is included before the next curated edit.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION taxonomy_invalidate_removal_adoption() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  UPDATE taxonomy_runs SET exclusions_adopted_at=NULL
  WHERE id=NEW.run_id AND tenant_id=NEW.tenant_id AND exclusions_adopted_at IS NOT NULL;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER taxonomy_removal_adoption_invalidated AFTER INSERT ON taxonomy_node_events
FOR EACH ROW WHEN (NEW.event_type='soft_remove') EXECUTE FUNCTION taxonomy_invalidate_removal_adoption();

-- +goose Down
DROP TRIGGER IF EXISTS taxonomy_removal_adoption_invalidated ON taxonomy_node_events;
DROP FUNCTION IF EXISTS taxonomy_invalidate_removal_adoption();
DROP TABLE taxonomy_topic_exclusions;
ALTER TABLE taxonomy_runs DROP COLUMN IF EXISTS exclusions_adopted_at;
