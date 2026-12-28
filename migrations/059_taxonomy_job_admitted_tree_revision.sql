-- +goose Up
-- Live-tree jobs (refresh, weekly, incoming) rebase tree_revision/tree_hash onto curator edits
-- instead of going stale. The first rebase keeps the revision the job was admitted on, so a new
-- Refresh request can still tell whether the tree changed since the running one started.
-- NULL means never rebased: tree_revision is still the admitted revision.
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_classification_jobs ADD COLUMN admitted_tree_revision BIGINT;

-- +goose Down
SET LOCAL lock_timeout = '1s';
ALTER TABLE taxonomy_classification_jobs DROP COLUMN admitted_tree_revision;
