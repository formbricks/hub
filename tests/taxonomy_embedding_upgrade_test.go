package tests

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func TestTaxonomyEmbeddingUpgradeRetainsUnchangedVectors(t *testing.T) {
	ctx := t.Context()
	fixture := newStaleRepairFixtures(t)
	repo := repository.NewEmbeddingsRepository(fixture.db)
	model := "taxonomy-upgrade-" + uuid.NewString()
	text, translation, rank := "Bonjour", "Hello", "1"
	unchanged := fixture.seed(ctx, t, models.FieldTypeText, &text, &translation)
	edited := fixture.seed(ctx, t, models.FieldTypeText, &text, &translation)
	writeIn := fixture.seed(ctx, t, models.FieldTypeText, &rank, nil)
	fixture.exec(ctx, t, `UPDATE feedback_records SET metadata=
 '{"question_type":"ranking","answer_origin":"write_in","other_text":"Login is confusing"}'::jsonb
 WHERE id=$1`, writeIn.ID)

	for _, id := range []uuid.UUID{unchanged.ID, edited.ID, writeIn.ID} {
		require.NoError(t, repo.Upsert(ctx, id, model, models.EmbeddingInputKindTaxonomyTranslated, unitVector(), nil))
	}

	// Seed the exact predecessor's three-column hash, independently of the new repository helper.
	fixture.exec(ctx, t, `UPDATE embeddings embedding SET source_hash=sha256(convert_to(concat_ws(chr(31),
 coalesce(octet_length(record.field_label),-1),record.field_label,
 coalesce(octet_length(record.value_text),-1),record.value_text,
 coalesce(octet_length(record.value_text_translated),-1),record.value_text_translated),'UTF8'))
 FROM feedback_records record WHERE embedding.feedback_record_id=record.id
 AND record.tenant_id=$1 AND embedding.model=$2`, fixture.tenantID, model)
	fixture.exec(ctx, t, `UPDATE feedback_records SET value_text='A different original' WHERE id=$1`, edited.ID)

	filter := repository.PendingEmbeddingsFilter{
		Model: model, InputKind: models.EmbeddingInputKindTaxonomyTranslated,
		RetryBefore: time.Now().Add(-15 * time.Minute),
	}
	require.ElementsMatch(t, []uuid.UUID{edited.ID, writeIn.ID},
		tenantPendingIDs(ctx, t, repo, fixture.tenantID, filter),
		"unchanged prior vectors stay current; changed originals and newly selected write-ins need repair")

	// Once the selected write-in has a new vector, the same repair path must not queue it again.
	require.NoError(t, repo.Upsert(ctx, writeIn.ID, model, models.EmbeddingInputKindTaxonomyTranslated, unitVector(), nil))
	require.Equal(t, []uuid.UUID{edited.ID}, tenantPendingIDs(ctx, t, repo, fixture.tenantID, filter))
}
