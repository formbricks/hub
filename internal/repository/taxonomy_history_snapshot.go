package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

const taxonomyHistoryChunkSize = 1000 // Matches the fixed FETCH count below.

// A non-holdable cursor keeps one MVCC snapshot across bounded fetches. Nothing is committed
// until admission finishes; cancellation rolls back the manifest and its counters together.
func freezeTaxonomyHistory(ctx context.Context, transaction tenantWriteTx, tenantID string, jobID uuid.UUID) (int64, int64, error) {
	if _, err := transaction.Exec(ctx, `DECLARE taxonomy_history_snapshot NO SCROLL CURSOR FOR
 SELECT fr.id,`+taxonomyEligibleOriginalTextSQL+` IS NOT NULL,
 COALESCE(CASE WHEN `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL
 THEN encode(sha256(convert_to(`+taxonomyOriginalAnswerTextSQL+`,'UTF8')),'hex') END,''),
 COALESCE(CASE WHEN `+taxonomyEligibleOriginalTextSQL+` IS NOT NULL THEN taxonomy_classification_input_hash(fr) END,''),
 (SELECT change.version FROM taxonomy_classification_source_versions change
 WHERE change.tenant_id=fr.tenant_id AND change.feedback_record_id=fr.id)
 FROM feedback_records fr WHERE fr.tenant_id=$1`, tenantID); err != nil {
		return 0, 0, fmt.Errorf("open taxonomy history snapshot: %w", err)
	}

	var included, excluded int64

	for {
		count, skipped, err := freezeTaxonomyHistoryChunk(ctx, transaction, tenantID, jobID)
		if err != nil {
			return 0, 0, err
		}

		included += count

		excluded += skipped
		if count+skipped == 0 {
			break
		}
	}

	if _, err := transaction.Exec(ctx, `UPDATE taxonomy_classification_jobs
 SET record_count=$3,excluded_count=$4,cutoff=(SELECT creation_time FROM pg_cursors WHERE name='taxonomy_history_snapshot')
 WHERE tenant_id=$1 AND id=$2`, tenantID, jobID, included, excluded); err != nil {
		return 0, 0, fmt.Errorf("save taxonomy history snapshot: %w", err)
	}

	if _, err := transaction.Exec(ctx, `CLOSE taxonomy_history_snapshot`); err != nil {
		return 0, 0, fmt.Errorf("close taxonomy history snapshot: %w", err)
	}

	return included, excluded, nil
}

func freezeTaxonomyHistoryChunk(ctx context.Context, transaction tenantWriteTx, tenantID string, jobID uuid.UUID) (int64, int64, error) {
	rows, err := transaction.Query(ctx, `FETCH FORWARD 1000 FROM taxonomy_history_snapshot`)
	if err != nil {
		return 0, 0, fmt.Errorf("fetch taxonomy history chunk: %w", err)
	}
	defer rows.Close()

	ids := make([]uuid.UUID, 0, taxonomyHistoryChunkSize)
	hashes, inputHashes := make([]string, 0, taxonomyHistoryChunkSize), make([]string, 0, taxonomyHistoryChunkSize)
	versions := make([]*int64, 0, taxonomyHistoryChunkSize)

	var excluded int64

	for rows.Next() {
		var (
			id              uuid.UUID
			eligible        bool
			hash, inputHash string
			version         *int64
		)
		if err := rows.Scan(&id, &eligible, &hash, &inputHash, &version); err != nil {
			return 0, 0, fmt.Errorf("read taxonomy history metadata: %w", err)
		}

		if !eligible {
			excluded++

			continue
		}

		ids = append(ids, id)
		hashes = append(hashes, hash)
		inputHashes = append(inputHashes, inputHash)
		versions = append(versions, version)
	}

	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate taxonomy history metadata: %w", err)
	}

	rows.Close()

	if len(ids) > 0 {
		if _, err := transaction.Exec(ctx, `INSERT INTO taxonomy_classification_inputs
 (job_id,tenant_id,feedback_record_id,source_hash,input_hash,change_version)
 SELECT $1,$2,id,source_hash,input_hash,version
 FROM unnest($3::uuid[],$4::text[],$5::text[],$6::bigint[]) AS snapshot(id,source_hash,input_hash,version)`,
			jobID, tenantID, ids, hashes, inputHashes, versions); err != nil {
			return 0, 0, fmt.Errorf("freeze taxonomy history chunk: %w", err)
		}
	}

	return int64(len(ids)), excluded, nil
}
