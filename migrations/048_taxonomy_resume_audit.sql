-- +goose Up
ALTER TABLE taxonomy_classification_requests
 ADD COLUMN actor_id varchar(255) CHECK (actor_id IS NULL OR btrim(actor_id) <> ''),
 ADD COLUMN operation text NOT NULL DEFAULT 'refresh' CHECK (operation IN ('refresh','resume'));
COMMENT ON COLUMN taxonomy_classification_requests.actor_id IS 'Application-authorized actor; NULL only for receipts predating Resume audit.';

-- +goose Down
ALTER TABLE taxonomy_classification_requests DROP COLUMN actor_id, DROP COLUMN operation;
