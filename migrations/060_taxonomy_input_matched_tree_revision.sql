-- +goose Up
-- A rebased live-tree job can checkpoint a batch computed against an earlier curated revision.
-- Keep the revision each record was matched against, so publication reports the vocabulary that
-- produced the evidence rather than the revision the job finished on. NULL means the checkpoint
-- predates this column: publication falls back to the run's revision, as before.
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_classification_inputs ADD COLUMN matched_tree_revision BIGINT;

-- +goose Down
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_classification_inputs DROP COLUMN matched_tree_revision;
