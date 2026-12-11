-- +goose Up
SET LOCAL lock_timeout = '1s';
-- A failed transaction retains this value; a later committed admission advances it.
-- Deferred failures cannot recreate cooldowns after that newer same-run success.
ALTER TABLE taxonomy_runs ADD COLUMN incoming_admission_generation BIGINT NOT NULL DEFAULT 0
 CHECK(incoming_admission_generation >= 0);

-- +goose Down
SET LOCAL lock_timeout = '1s';
-- Stop admission dispatchers before rolling back this private concurrency fence.
ALTER TABLE taxonomy_runs DROP COLUMN incoming_admission_generation;
