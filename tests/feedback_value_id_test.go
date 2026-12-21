package tests

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/config"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/pkg/database"
)

// TestFeedbackRecords_ValueIDRoundTrip locks the create/read/update paths for
// value_id: a categorical answer can carry both value_text (display label) and
// value_id (stable key), both round-trip through the shared scanFeedbackRecord, an update
// changes value_id, and an unrelated update leaves it intact.
func TestFeedbackRecords_ValueIDRoundTrip(t *testing.T) {
	ctx := context.Background()

	cfg, err := config.Load()
	require.NoError(t, err)

	db, err := database.NewPostgresPool(ctx, cfg.Database.URL, database.WithPoolConfig(cfg.Database.PoolConfig()))
	require.NoError(t, err)

	defer db.Close()

	repo := repository.NewFeedbackRecordsRepository(db)

	tenantID := testTenantID("value-id")
	valueText := "Very satisfied"
	valueID := "opt_very_satisfied"

	created, err := repo.Create(ctx, &models.CreateFeedbackRecordRequest{
		SourceType:   "formbricks",
		FieldID:      "csat",
		FieldType:    models.FieldTypeCategorical,
		ValueText:    &valueText,
		ValueID:      &valueID,
		TenantID:     tenantID,
		SubmissionID: testTenantID("submission"),
	}, nil)
	require.NoError(t, err)
	require.NotNil(t, created.ValueID)
	assert.Equal(t, valueID, *created.ValueID)
	require.NotNil(t, created.ValueText)
	assert.Equal(t, valueText, *created.ValueText)

	// Round-trips via GetByID (shared scan path).
	got, err := repo.GetByID(ctx, created.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ValueID)
	assert.Equal(t, valueID, *got.ValueID)

	// Update changes value_id.
	newID := "opt_neutral"
	updated, _, err := repo.Update(ctx, created.ID, &models.UpdateFeedbackRecordRequest{ValueID: models.OptionalOf(newID)}, nil)
	require.NoError(t, err)
	require.NotNil(t, updated.ValueID)
	assert.Equal(t, newID, *updated.ValueID)

	// An unrelated update leaves value_id intact.
	newLabel := "Neutral"
	afterUnrelated, _, err := repo.Update(ctx, created.ID, &models.UpdateFeedbackRecordRequest{ValueText: &newLabel}, nil)
	require.NoError(t, err)
	require.NotNil(t, afterUnrelated.ValueID)
	assert.Equal(t, newID, *afterUnrelated.ValueID, "value_id survives an unrelated update")
}

// TestFeedbackRecords_ListFilterByValueID locks the value_id list filter (the "update all records
// for option X" flow): listing a tenant filtered by value_id returns only the records carrying that
// option id, across submissions.
func TestFeedbackRecords_ListFilterByValueID(t *testing.T) {
	ctx := context.Background()

	cfg, err := config.Load()
	require.NoError(t, err)

	db, err := database.NewPostgresPool(ctx, cfg.Database.URL, database.WithPoolConfig(cfg.Database.PoolConfig()))
	require.NoError(t, err)

	defer db.Close()

	repo := repository.NewFeedbackRecordsRepository(db)

	tenantID := testTenantID("value-id-filter")
	label := "Very satisfied"
	wantID := "opt_very_satisfied"
	otherID := "opt_neutral"

	// Two records for the target option (distinct submissions) and one for another option.
	createOption := func(submission, optionID string) {
		_, createErr := repo.Create(ctx, &models.CreateFeedbackRecordRequest{
			SourceType:   "formbricks",
			FieldID:      "csat",
			FieldType:    models.FieldTypeCategorical,
			ValueText:    &label,
			ValueID:      &optionID,
			TenantID:     tenantID,
			SubmissionID: submission,
		}, nil)
		require.NoError(t, createErr)
	}
	createOption(testTenantID("sub-a"), wantID)
	createOption(testTenantID("sub-b"), wantID)
	createOption(testTenantID("sub-c"), otherID)

	records, _, err := repo.List(ctx, &models.ListFeedbackRecordsFilters{TenantID: &tenantID, ValueID: []string{wantID}})
	require.NoError(t, err)
	assert.Len(t, records, 2, "only the two records with the target value_id are returned")

	for _, rec := range records {
		require.NotNil(t, rec.ValueID)
		assert.Equal(t, wantID, *rec.ValueID)
	}
}

// TestFeedbackRecords_UpdateClearsMergePatchMembersOnNull locks the RFC 7396 update semantics end to
// end against Postgres (ENG-8151): an explicit null clears value_id, value_number, value_boolean,
// value_date and user_id to SQL NULL; clearing again is a harmless no-op; an absent member — while
// an unrelated field is updated — leaves the stored value intact; and a value still sets it.
func TestFeedbackRecords_UpdateClearsMergePatchMembersOnNull(t *testing.T) {
	ctx := context.Background()

	cfg, err := config.Load()
	require.NoError(t, err)

	db, err := database.NewPostgresPool(ctx, cfg.Database.URL, database.WithPoolConfig(cfg.Database.PoolConfig()))
	require.NoError(t, err)

	defer db.Close()

	repo := repository.NewFeedbackRecordsRepository(db)

	valueText, valueID, userID := "Very satisfied", "opt_very_satisfied", "user-1"
	valueNumber, valueBoolean := 5.0, true
	valueDate := time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)

	created, err := repo.Create(ctx, &models.CreateFeedbackRecordRequest{
		SourceType:   "formbricks",
		FieldID:      "csat",
		FieldType:    models.FieldTypeCategorical,
		ValueText:    &valueText,
		ValueID:      &valueID,
		ValueNumber:  &valueNumber,
		ValueBoolean: &valueBoolean,
		ValueDate:    &valueDate,
		UserID:       &userID,
		TenantID:     testTenantID("value-id-clear"),
		SubmissionID: testTenantID("submission"),
	}, nil)
	require.NoError(t, err)

	// An unrelated update leaves every absent member intact.
	newLabel := "Satisfied"
	afterUnrelated, _, err := repo.Update(ctx, created.ID, &models.UpdateFeedbackRecordRequest{ValueText: &newLabel}, nil)
	require.NoError(t, err)
	require.NotNil(t, afterUnrelated.ValueID)
	assert.Equal(t, valueID, *afterUnrelated.ValueID)
	require.NotNil(t, afterUnrelated.UserID)
	assert.Equal(t, userID, *afterUnrelated.UserID)
	assert.NotNil(t, afterUnrelated.ValueNumber)
	assert.NotNil(t, afterUnrelated.ValueBoolean)
	assert.NotNil(t, afterUnrelated.ValueDate)

	clearAll := &models.UpdateFeedbackRecordRequest{
		ValueID:      models.OptionalNull[string](),
		ValueNumber:  models.OptionalNull[float64](),
		ValueBoolean: models.OptionalNull[bool](),
		ValueDate:    models.OptionalNull[time.Time](),
		UserID:       models.OptionalNull[string](),
	}

	assertCleared := func(t *testing.T, record *models.FeedbackRecord) {
		t.Helper()
		assert.Nil(t, record.ValueID, "value_id")
		assert.Nil(t, record.ValueNumber, "value_number")
		assert.Nil(t, record.ValueBoolean, "value_boolean")
		assert.Nil(t, record.ValueDate, "value_date")
		assert.Nil(t, record.UserID, "user_id")
		require.NotNil(t, record.ValueText)
		assert.Equal(t, newLabel, *record.ValueText, "value_text is not a cleared member")
	}

	cleared, previous, err := repo.Update(ctx, created.ID, clearAll, nil)
	require.NoError(t, err)
	assertCleared(t, cleared)
	require.NotNil(t, previous)
	assert.Equal(t, []string{"value_id", "value_number", "value_boolean", "value_date", "user_id"},
		clearAll.FieldsChangedFrom(previous), "every clear over a stored value is a change")

	// Read back through the shared scan path: the columns are SQL NULL, not empty values.
	got, err := repo.GetByID(ctx, created.ID)
	require.NoError(t, err)
	assertCleared(t, got)

	// Clearing again succeeds and changes nothing, so it fires no update event.
	clearedAgain, previousAgain, err := repo.Update(ctx, created.ID, clearAll, nil)
	require.NoError(t, err)
	assertCleared(t, clearedAgain)
	assert.Empty(t, clearAll.FieldsChangedFrom(previousAgain), "clearing an already-NULL column is not a change")

	// A value still sets a cleared member.
	reset, _, err := repo.Update(ctx, created.ID, &models.UpdateFeedbackRecordRequest{ValueID: models.OptionalOf("opt_neutral")}, nil)
	require.NoError(t, err)
	require.NotNil(t, reset.ValueID)
	assert.Equal(t, "opt_neutral", *reset.ValueID)
}
