package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// The scope lock serializes append and compaction. Include retired siblings because
// legacy append queries also consider their stored positions.
func ensureSiblingAppendCapacity(
	ctx context.Context, transaction tenantWriteTx, runID, parentID uuid.UUID, slots int64,
) error {
	_, err := transaction.Exec(ctx, `WITH capacity AS (
 SELECT COALESCE(max(sort_order)::bigint,-1)+$3 > 2147483647 AS needs_compaction
 FROM taxonomy_nodes WHERE run_id=$1 AND parent_id=$2
), siblings AS (
 SELECT id,row_number() OVER(ORDER BY sort_order,id)-1 AS position
 FROM taxonomy_nodes WHERE run_id=$1 AND parent_id=$2
)
 UPDATE taxonomy_nodes node SET sort_order=siblings.position,updated_at=NOW()
 FROM siblings,capacity WHERE capacity.needs_compaction AND node.id=siblings.id AND node.run_id=$1
 AND node.sort_order IS DISTINCT FROM siblings.position`, runID, parentID, slots)
	if err != nil {
		return fmt.Errorf("reserve topic sibling positions: %w", err)
	}

	return nil
}
