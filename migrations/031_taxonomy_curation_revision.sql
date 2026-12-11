-- +goose up
-- A generation run that anchors the live curated tree keeps its identity across later jobs.
-- Existing topic IDs and assignments stay in place; edits advance this compare-and-set token.
ALTER TABLE taxonomy_runs ADD COLUMN curation_revision BIGINT NOT NULL DEFAULT 1;
ALTER TABLE taxonomy_runs ADD CONSTRAINT taxonomy_runs_curation_revision_positive CHECK (curation_revision > 0);

-- +goose down
ALTER TABLE taxonomy_runs DROP COLUMN curation_revision;
