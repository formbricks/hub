package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/datatypes"
	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/pkg/cursor"
)

type mockFeedbackRecordsRepo struct {
	record                     *models.FeedbackRecord
	createHookSet              bool                   // whether Create got a write hook (the explicit-transaction path)
	previousRecord             *models.FeedbackRecord // pre-update row Update returns; falls back to record when nil
	createReq                  *models.CreateFeedbackRecordRequest
	createBatchCalled          bool
	createBatchTenantID        string
	createBatchReqs            []models.CreateFeedbackRecordRequest
	createBatchDuplicates      map[int]*models.FeedbackRecord // request index -> existing row
	createBatchErr             error
	deleteByUserGroups         []models.DeletedFeedbackRecordsByTenant
	deletedID                  uuid.UUID
	deleteByIDsCalled          bool
	deleteByIDsTenantID        string
	deleteByIDsIDs             []uuid.UUID
	deleteByIDsResult          []uuid.UUID
	deleteByIDsErr             error
	deleteByUserFilters        *models.DeleteFeedbackRecordsByUserFilters
	translationBackfillTargets []models.TranslationBackfillTarget
	translationBackfillErr     error
	tenantBackfillTargets      []models.TranslationBackfillTarget
	tenantBackfillErr          error
	sentimentBackfillTargets   []uuid.UUID
	sentimentBackfillErr       error
	emotionsBackfillTargets    []uuid.UUID
	emotionsBackfillErr        error

	countErr    error
	countResult int
	countCalled bool

	setSentimentCalled bool
	setSentimentLabel  *models.SentimentValue
	setSentimentScore  *float64

	setEmotionsCalled   bool
	setEmotionsLabels   []models.EmotionValue
	clearEmotionsCalled bool

	// List/ListAfterCursor: the page to return, plus what the service passed in. listFilters is
	// captured so tests can assert the sort defaults the service resolves before delegating.
	listRecords      []models.FeedbackRecord
	listHasMore      bool
	listFilters      *models.ListFeedbackRecordsFilters
	listCursorCalled bool
	listCursorValue  time.Time
	listCursorID     uuid.UUID
}

// CreateBatch creates every request except those listed in createBatchDuplicates, and runs hook
// with the created rows, as the repository does inside its transaction.
func (m *mockFeedbackRecordsRepo) CreateBatch(
	ctx context.Context, tenantID string, reqs []models.CreateFeedbackRecordRequest, hook repository.BatchRecordWriteHook,
) ([]repository.BatchCreateOutcome, error) {
	m.createBatchCalled = true
	m.createBatchTenantID = tenantID

	m.createBatchReqs = append([]models.CreateFeedbackRecordRequest(nil), reqs...)

	if m.createBatchErr != nil {
		return nil, m.createBatchErr
	}

	outcomes := make([]repository.BatchCreateOutcome, len(reqs))
	created := make([]*models.FeedbackRecord, 0, len(reqs))

	for i := range reqs {
		if existing, ok := m.createBatchDuplicates[i]; ok {
			outcomes[i] = repository.BatchCreateOutcome{Record: existing}

			continue
		}

		record := &models.FeedbackRecord{
			ID: uuid.Must(uuid.NewV7()), TenantID: reqs[i].TenantID, SubmissionID: reqs[i].SubmissionID,
			FieldID: reqs[i].FieldID, FieldType: reqs[i].FieldType, ValueText: reqs[i].ValueText,
		}
		outcomes[i] = repository.BatchCreateOutcome{Record: record, Created: true}
		created = append(created, record)
	}

	if hook != nil && len(created) > 0 {
		if err := hook(ctx, nil, created); err != nil {
			return nil, err
		}
	}

	return outcomes, nil
}

// Create, Update and SetTranslation run the write hook the way the repository does, with a nil
// transaction (the mock inserters ignore it); a hook error fails the write.
func (m *mockFeedbackRecordsRepo) Create(
	ctx context.Context, req *models.CreateFeedbackRecordRequest, hook repository.RecordWriteHook,
) (*models.FeedbackRecord, error) {
	reqCopy := *req
	m.createReq = &reqCopy
	m.createHookSet = hook != nil

	record := m.record
	if record == nil {
		record = &models.FeedbackRecord{
			TenantID: req.TenantID, FieldType: req.FieldType, FieldLabel: req.FieldLabel, ValueText: req.ValueText,
		}
	}

	if hook != nil {
		if err := hook(ctx, nil, record, nil); err != nil {
			return nil, err
		}
	}

	return record, nil
}

func (m *mockFeedbackRecordsRepo) GetByID(_ context.Context, _ uuid.UUID) (*models.FeedbackRecord, error) {
	return m.record, nil
}

func (m *mockFeedbackRecordsRepo) GetByIDForTenant(_ context.Context, _ uuid.UUID, tenantID string) (*models.FeedbackRecord, error) {
	if m.record == nil || m.record.TenantID != tenantID {
		return nil, huberrors.NewNotFoundError("feedback_record", "not found")
	}

	return m.record, nil
}

func (m *mockFeedbackRecordsRepo) List(
	_ context.Context, filters *models.ListFeedbackRecordsFilters,
) ([]models.FeedbackRecord, bool, error) {
	m.listFilters = filters

	return m.listRecords, m.listHasMore, nil
}

func (m *mockFeedbackRecordsRepo) ListAfterCursor(
	_ context.Context, filters *models.ListFeedbackRecordsFilters, cursorValue time.Time, cursorID uuid.UUID,
) ([]models.FeedbackRecord, bool, error) {
	m.listFilters = filters
	m.listCursorCalled = true
	m.listCursorValue = cursorValue
	m.listCursorID = cursorID

	return m.listRecords, m.listHasMore, nil
}

func (m *mockFeedbackRecordsRepo) Update(
	ctx context.Context, _ uuid.UUID, _ *models.UpdateFeedbackRecordRequest, hook repository.RecordWriteHook,
) (*models.FeedbackRecord, *models.FeedbackRecord, error) {
	if m.record != nil {
		previous := m.record
		if m.previousRecord != nil {
			previous = m.previousRecord
		}

		if hook != nil {
			if err := hook(ctx, nil, m.record, previous); err != nil {
				return nil, nil, err
			}
		}

		return m.record, previous, nil
	}

	return nil, nil, errors.New("not implemented")
}

func (m *mockFeedbackRecordsRepo) SetTranslation(
	ctx context.Context, _ uuid.UUID, _ *string, _, _ string, _ func(valueText *string) bool,
	hook repository.RecordWriteHook,
) error {
	if hook != nil {
		return hook(ctx, nil, nil, nil)
	}

	return nil
}

func (m *mockFeedbackRecordsRepo) SetSentiment(
	_ context.Context, _ uuid.UUID, sentiment *models.SentimentValue, score *float64,
	_ func(valueText *string) bool,
) error {
	m.setSentimentCalled = true
	m.setSentimentLabel = sentiment
	m.setSentimentScore = score

	return nil
}

func (m *mockFeedbackRecordsRepo) ClearEmotions(
	_ context.Context, _ uuid.UUID, _ func(valueText *string) bool,
) error {
	m.clearEmotionsCalled = true

	return nil
}

func (m *mockFeedbackRecordsRepo) SetEmotions(
	_ context.Context, _ uuid.UUID, emotions []models.EmotionValue, _ func(valueText *string) bool,
) error {
	m.setEmotionsCalled = true
	m.setEmotionsLabels = emotions

	return nil
}

func (m *mockFeedbackRecordsRepo) ListTranslationBackfillTargets(
	_ context.Context, afterID uuid.UUID, _ int, _ string,
) ([]models.TranslationBackfillTarget, error) {
	if m.translationBackfillErr != nil {
		return nil, m.translationBackfillErr
	}

	// First page (afterID == Nil) returns the configured set; later pages are empty.
	if afterID != uuid.Nil {
		return nil, nil
	}

	return m.translationBackfillTargets, nil
}

func (m *mockFeedbackRecordsRepo) ListTranslationBackfillTargetsForTenant(
	_ context.Context, _ string, afterID uuid.UUID, _ int, _ string,
) ([]models.TranslationBackfillTarget, error) {
	if m.tenantBackfillErr != nil {
		return nil, m.tenantBackfillErr
	}

	// First page (afterID == Nil) returns the configured set; later pages are empty, so
	// the keyset loop terminates after one short page.
	if afterID != uuid.Nil {
		return nil, nil
	}

	return m.tenantBackfillTargets, nil
}

func (m *mockFeedbackRecordsRepo) ListSentimentBackfillTargets(
	_ context.Context, afterID uuid.UUID, _ int,
) ([]uuid.UUID, error) {
	if m.sentimentBackfillErr != nil {
		return nil, m.sentimentBackfillErr
	}

	if afterID != uuid.Nil {
		return nil, nil
	}

	return m.sentimentBackfillTargets, nil
}

func (m *mockFeedbackRecordsRepo) ListEmotionsBackfillTargets(
	_ context.Context, afterID uuid.UUID, _ int,
) ([]uuid.UUID, error) {
	if m.emotionsBackfillErr != nil {
		return nil, m.emotionsBackfillErr
	}

	if afterID != uuid.Nil {
		return nil, nil
	}

	return m.emotionsBackfillTargets, nil
}

func (m *mockFeedbackRecordsRepo) Delete(_ context.Context, id uuid.UUID) error {
	m.deletedID = id

	return nil
}

func (m *mockFeedbackRecordsRepo) DeleteByIDs(
	_ context.Context, tenantID string, ids []uuid.UUID,
) ([]uuid.UUID, error) {
	m.deleteByIDsCalled = true
	m.deleteByIDsTenantID = tenantID
	m.deleteByIDsIDs = ids

	return m.deleteByIDsResult, m.deleteByIDsErr
}

func (m *mockFeedbackRecordsRepo) DeleteByUser(
	_ context.Context, filters *models.DeleteFeedbackRecordsByUserFilters,
) ([]models.DeletedFeedbackRecordsByTenant, error) {
	m.deleteByUserFilters = filters

	return m.deleteByUserGroups, nil
}

func (m *mockFeedbackRecordsRepo) Count(
	_ context.Context, _ *models.ListFeedbackRecordsFilters,
) (int, error) {
	m.countCalled = true

	return m.countResult, m.countErr
}

// TestFeedbackRecordsService_CountFeedbackRecords locks the count behaviour:
// the service layer passes filters through to the repo and propagates its result or error.
func TestFeedbackRecordsService_CountFeedbackRecords(t *testing.T) {
	t.Run("returns count from repo", func(t *testing.T) {
		repo := &mockFeedbackRecordsRepo{countResult: 42}
		svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

		tenantID := "org-123"

		count, err := svc.CountFeedbackRecords(context.Background(), &models.ListFeedbackRecordsFilters{
			TenantID: &tenantID,
		})
		if err != nil {
			t.Fatalf("CountFeedbackRecords() error = %v", err)
		}

		if count != 42 {
			t.Fatalf("count = %d, want 42", count)
		}

		if !repo.countCalled {
			t.Fatal("repo Count was not called")
		}
	})

	t.Run("propagates nil filters as empty", func(t *testing.T) {
		repo := &mockFeedbackRecordsRepo{countResult: 7}
		svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

		count, err := svc.CountFeedbackRecords(context.Background(), nil)
		if err != nil {
			t.Fatalf("CountFeedbackRecords(nil) error = %v", err)
		}

		if count != 7 {
			t.Fatalf("count = %d, want 7", count)
		}

		if !repo.countCalled {
			t.Fatal("repo Count was not called with nil filters")
		}
	})

	t.Run("propagates repo error", func(t *testing.T) {
		repo := &mockFeedbackRecordsRepo{countErr: errors.New("db error")}
		svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

		tenantID := "org-123"

		_, err := svc.CountFeedbackRecords(context.Background(), &models.ListFeedbackRecordsFilters{
			TenantID: &tenantID,
		})
		if err == nil {
			t.Fatal("CountFeedbackRecords() = nil error, want propagated error")
		}

		if !strings.Contains(err.Error(), "db error") {
			t.Fatalf("error = %v, want to contain 'db error'", err)
		}

		if !repo.countCalled {
			t.Fatal("repo Count was not called on error path")
		}
	})
}

func TestFeedbackRecordsService_DeleteFeedbackRecord_PublishesTenantAwareDeletedEvent(t *testing.T) {
	ctx := context.Background()
	recordID := uuid.Must(uuid.NewV7())
	tenantID := "org-123"
	repo := &mockFeedbackRecordsRepo{record: &models.FeedbackRecord{ID: recordID, TenantID: tenantID}}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	err := svc.DeleteFeedbackRecord(ctx, recordID)
	if err != nil {
		t.Fatalf("DeleteFeedbackRecord() error = %v", err)
	}

	if repo.deletedID != recordID {
		t.Fatalf("deletedID = %v, want %v", repo.deletedID, recordID)
	}

	assertDeletedEventData(t, publisher, datatypes.FeedbackRecordDeleted, tenantID, []uuid.UUID{recordID})
}

func TestFeedbackRecordsService_DeleteFeedbackRecordsByIDs_PublishesTenantAwareDeletedEvent(t *testing.T) {
	ctx := context.Background()
	idA := uuid.Must(uuid.NewV7())
	idB := uuid.Must(uuid.NewV7())
	idC := uuid.Must(uuid.NewV7())
	tenantID := "org-123"
	repo := &mockFeedbackRecordsRepo{deleteByIDsResult: []uuid.UUID{idA, idC}}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	deletedIDs, err := svc.DeleteFeedbackRecordsByIDs(ctx, " "+tenantID+" ", []uuid.UUID{idA, idB, idC})
	if err != nil {
		t.Fatalf("DeleteFeedbackRecordsByIDs() error = %v", err)
	}

	if !repo.deleteByIDsCalled {
		t.Fatal("repo DeleteByIDs was not called")
	}

	if repo.deleteByIDsTenantID != tenantID {
		t.Fatalf("repo tenantID = %q, want %q", repo.deleteByIDsTenantID, tenantID)
	}

	if len(repo.deleteByIDsIDs) != 3 {
		t.Fatalf("repo ids length = %d, want 3", len(repo.deleteByIDsIDs))
	}

	if len(deletedIDs) != 2 || deletedIDs[0] != idA || deletedIDs[1] != idC {
		t.Fatalf("deletedIDs = %v, want [%v %v]", deletedIDs, idA, idC)
	}

	assertDeletedEventData(t, publisher, datatypes.FeedbackRecordDeleted, tenantID, []uuid.UUID{idA, idC})
}

func TestFeedbackRecordsService_DeleteFeedbackRecordsByIDs_NoEventWhenNothingDeleted(t *testing.T) {
	ctx := context.Background()
	repo := &mockFeedbackRecordsRepo{deleteByIDsResult: []uuid.UUID{}}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	deletedIDs, err := svc.DeleteFeedbackRecordsByIDs(ctx, "org-123", []uuid.UUID{uuid.Must(uuid.NewV7())})
	if err != nil {
		t.Fatalf("DeleteFeedbackRecordsByIDs() error = %v", err)
	}

	if len(deletedIDs) != 0 {
		t.Fatalf("deletedIDs = %v, want empty", deletedIDs)
	}

	if publisher.callCount != 0 {
		t.Fatalf("published %d event(s), want 0", publisher.callCount)
	}
}

func TestFeedbackRecordsService_DeleteFeedbackRecordsByIDs_PropagatesRepoError(t *testing.T) {
	ctx := context.Background()
	repo := &mockFeedbackRecordsRepo{deleteByIDsErr: errors.New("db error")}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	_, err := svc.DeleteFeedbackRecordsByIDs(ctx, "org-123", []uuid.UUID{uuid.Must(uuid.NewV7())})
	if err == nil {
		t.Fatal("DeleteFeedbackRecordsByIDs() error = nil, want propagated error")
	}

	if !strings.Contains(err.Error(), "db error") {
		t.Fatalf("error = %v, want to contain 'db error'", err)
	}

	if publisher.callCount != 0 {
		t.Fatalf("published %d event(s) on error, want 0", publisher.callCount)
	}
}

func TestFeedbackRecordsService_DeleteFeedbackRecordsByIDs_RejectsInvalidInput(t *testing.T) {
	ctx := context.Background()

	tooManyIDs := make([]uuid.UUID, 0, models.MaxBatchDeleteFeedbackRecordIDs+1)
	for range models.MaxBatchDeleteFeedbackRecordIDs + 1 {
		tooManyIDs = append(tooManyIDs, uuid.Must(uuid.NewV7()))
	}

	validID := uuid.Must(uuid.NewV7())

	cases := []struct {
		name     string
		tenantID string
		ids      []uuid.UUID
	}{
		{name: "blank tenant", tenantID: "   ", ids: []uuid.UUID{validID}},
		{name: "overlength tenant", tenantID: strings.Repeat("a", maxTenantIDLength+1), ids: []uuid.UUID{validID}},
		{name: "empty ids", tenantID: "org-123", ids: nil},
		{name: "too many ids", tenantID: "org-123", ids: tooManyIDs},
		{name: "duplicate ids", tenantID: "org-123", ids: []uuid.UUID{validID, validID}},
		{name: "null uuid", tenantID: "org-123", ids: []uuid.UUID{uuid.Nil}},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repo := &mockFeedbackRecordsRepo{}
			svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

			_, err := svc.DeleteFeedbackRecordsByIDs(ctx, testCase.tenantID, testCase.ids)
			if !errors.Is(err, huberrors.ErrValidation) {
				t.Fatalf("DeleteFeedbackRecordsByIDs() error = %v, want validation error", err)
			}

			if repo.deleteByIDsCalled {
				t.Fatal("repo DeleteByIDs was called, want validation before repository")
			}
		})
	}
}

func TestFeedbackRecordsService_CreateFeedbackRecord_NormalizesTenantID(t *testing.T) {
	ctx := context.Background()
	inputTenantID := " org-123 "
	repo := &mockFeedbackRecordsRepo{}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	record, err := svc.CreateFeedbackRecord(ctx, &models.CreateFeedbackRecordRequest{
		SourceType:   "formbricks",
		FieldID:      "field-1",
		FieldType:    models.FieldTypeText,
		TenantID:     inputTenantID,
		SubmissionID: "submission-1",
	})
	if err != nil {
		t.Fatalf("CreateFeedbackRecord() error = %v", err)
	}

	if repo.createReq == nil {
		t.Fatal("repo Create request = nil")
	}

	if repo.createReq.TenantID != "org-123" {
		t.Fatalf("repo TenantID = %q, want org-123", repo.createReq.TenantID)
	}

	if record.TenantID != "org-123" {
		t.Fatalf("record TenantID = %q, want org-123", record.TenantID)
	}

	if publisher.callCount != 1 || publisher.eventType != datatypes.FeedbackRecordCreated {
		t.Fatalf("published event = (%d, %s), want one feedback_record.created", publisher.callCount, publisher.eventType)
	}
}

func TestFeedbackRecordsService_DeleteFeedbackRecordsByUser_PublishesTenantAwareDeletedEventsByTenant(t *testing.T) {
	ctx := context.Background()
	tenantA := "org-123"
	tenantB := "org-456"
	tenantAIDs := []uuid.UUID{uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())}
	tenantBIDs := []uuid.UUID{uuid.Must(uuid.NewV7())}
	repo := &mockFeedbackRecordsRepo{
		deleteByUserGroups: []models.DeletedFeedbackRecordsByTenant{
			{TenantID: tenantA, IDs: tenantAIDs},
			{TenantID: tenantB, IDs: tenantBIDs},
		},
	}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	count, err := svc.DeleteFeedbackRecordsByUser(ctx, &models.DeleteFeedbackRecordsByUserFilters{UserID: " user-123 "})
	if err != nil {
		t.Fatalf("DeleteFeedbackRecordsByUser() error = %v", err)
	}

	if repo.deleteByUserFilters == nil {
		t.Fatal("repo DeleteByUser filters = nil")
	}

	if repo.deleteByUserFilters.UserID != "user-123" {
		t.Fatalf("repo UserID = %q, want user-123", repo.deleteByUserFilters.UserID)
	}

	if repo.deleteByUserFilters.TenantID != nil {
		t.Fatalf("repo TenantID = %q, want nil for all-tenant delete", *repo.deleteByUserFilters.TenantID)
	}

	if count != len(tenantAIDs)+len(tenantBIDs) {
		t.Fatalf("count = %d, want %d", count, len(tenantAIDs)+len(tenantBIDs))
	}

	assertDeletedEventDataAt(t, publisher, 0, datatypes.FeedbackRecordDeleted, tenantA, tenantAIDs)
	assertDeletedEventDataAt(t, publisher, 1, datatypes.FeedbackRecordDeleted, tenantB, tenantBIDs)
}

func TestFeedbackRecordsService_DeleteFeedbackRecordsByUser_NormalizesTenantFilter(t *testing.T) {
	ctx := context.Background()
	tenantID := " org-123 "
	deletedID := uuid.Must(uuid.NewV7())
	repo := &mockFeedbackRecordsRepo{
		deleteByUserGroups: []models.DeletedFeedbackRecordsByTenant{
			{TenantID: "org-123", IDs: []uuid.UUID{deletedID}},
		},
	}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	count, err := svc.DeleteFeedbackRecordsByUser(ctx, &models.DeleteFeedbackRecordsByUserFilters{
		UserID:   "user-123",
		TenantID: &tenantID,
	})
	if err != nil {
		t.Fatalf("DeleteFeedbackRecordsByUser() error = %v", err)
	}

	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}

	if repo.deleteByUserFilters == nil || repo.deleteByUserFilters.TenantID == nil {
		t.Fatal("repo TenantID = nil, want normalized tenant")
	}

	if *repo.deleteByUserFilters.TenantID != "org-123" {
		t.Fatalf("repo TenantID = %q, want org-123", *repo.deleteByUserFilters.TenantID)
	}

	assertDeletedEventData(t, publisher, datatypes.FeedbackRecordDeleted, "org-123", []uuid.UUID{deletedID})
}

func TestFeedbackRecordsService_DeleteFeedbackRecordsByUser_RejectsOverlengthTenantFilter(t *testing.T) {
	ctx := context.Background()
	tenantID := strings.Repeat("a", maxTenantIDLength+1)
	repo := &mockFeedbackRecordsRepo{}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	count, err := svc.DeleteFeedbackRecordsByUser(ctx, &models.DeleteFeedbackRecordsByUserFilters{
		UserID:   "user-123",
		TenantID: &tenantID,
	})
	if !errors.Is(err, huberrors.ErrValidation) {
		t.Fatalf("DeleteFeedbackRecordsByUser() error = %v, want validation error", err)
	}

	if count != 0 {
		t.Fatalf("count = %d, want 0", count)
	}

	if repo.deleteByUserFilters != nil {
		t.Fatal("repo DeleteByUser was called, want validation before repository")
	}

	if publisher.callCount != 0 {
		t.Fatalf("published %d events, want 0", publisher.callCount)
	}
}

func TestFeedbackRecordsService_DeleteFeedbackRecordsByUser_RejectsOverlengthUserID(t *testing.T) {
	ctx := context.Background()
	userID := strings.Repeat("a", maxUserIDLength+1)
	repo := &mockFeedbackRecordsRepo{}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	count, err := svc.DeleteFeedbackRecordsByUser(ctx, &models.DeleteFeedbackRecordsByUserFilters{UserID: userID})
	if !errors.Is(err, huberrors.ErrValidation) {
		t.Fatalf("DeleteFeedbackRecordsByUser() error = %v, want validation error", err)
	}

	if count != 0 {
		t.Fatalf("count = %d, want 0", count)
	}

	if repo.deleteByUserFilters != nil {
		t.Fatal("repo DeleteByUser was called, want validation before repository")
	}

	if publisher.callCount != 0 {
		t.Fatalf("published %d events, want 0", publisher.callCount)
	}
}

func TestFeedbackRecordsService_DeleteFeedbackRecordsByUser_RequiresUserID(t *testing.T) {
	ctx := context.Background()
	repo := &mockFeedbackRecordsRepo{
		deleteByUserGroups: []models.DeletedFeedbackRecordsByTenant{
			{TenantID: "org-123", IDs: []uuid.UUID{uuid.Must(uuid.NewV7())}},
		},
	}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	count, err := svc.DeleteFeedbackRecordsByUser(ctx, &models.DeleteFeedbackRecordsByUserFilters{})
	if !errors.Is(err, ErrUserIDRequired) {
		t.Fatalf("DeleteFeedbackRecordsByUser() error = %v, want ErrUserIDRequired", err)
	}

	if count != 0 {
		t.Fatalf("count = %d, want 0", count)
	}

	if publisher.callCount != 0 {
		t.Fatalf("published %d events, want 0", publisher.callCount)
	}
}

func TestFeedbackRecordsService_SetTranslation_RequiresLangKey(t *testing.T) {
	svc := NewFeedbackRecordsService(&mockFeedbackRecordsRepo{}, nil, "", nil, nil, "", 0, "")
	translated := "Hallo"

	// A translation with a blank lang key is rejected before reaching the repo.
	if err := svc.SetTranslation(context.Background(), uuid.New(), &translated, "  ", nil); !errors.Is(err, ErrTranslationLangKeyRequired) {
		t.Fatalf("err = %v, want ErrTranslationLangKeyRequired", err)
	}

	// Clearing (nil translation) with an empty key is allowed.
	if err := svc.SetTranslation(context.Background(), uuid.New(), nil, "", nil); err != nil {
		t.Fatalf("clear err = %v, want nil", err)
	}
}

// Translation enqueue persistence and tenant propagation are exercised against real Postgres
// in tests/embedding_transactional_enqueue_test.go; a nil transaction cannot model that boundary.

func TestFeedbackRecordsService_SetSentiment_Persists(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	label := models.SentimentPositive
	score := 0.5

	if err := svc.SetSentiment(context.Background(), uuid.New(), &label, &score, nil); err != nil {
		t.Fatalf("SetSentiment() error = %v", err)
	}

	if !repo.setSentimentCalled || repo.setSentimentLabel == nil || repo.setSentimentScore == nil {
		t.Fatalf("repo not called with label+score: %+v", repo)
	}

	if *repo.setSentimentLabel != models.SentimentPositive || *repo.setSentimentScore != 0.5 {
		t.Fatalf("repo got (%v, %v), want (positive, 0.5)", *repo.setSentimentLabel, *repo.setSentimentScore)
	}
}

func TestFeedbackRecordsService_SetSentiment_ClearsWithNil(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	if err := svc.SetSentiment(context.Background(), uuid.New(), nil, nil, nil); err != nil {
		t.Fatalf("SetSentiment(clear) error = %v", err)
	}

	if !repo.setSentimentCalled {
		t.Fatal("clearing must still write (nulls both columns)")
	}

	if repo.setSentimentLabel != nil || repo.setSentimentScore != nil {
		t.Fatalf("clear passed (%v, %v), want (nil, nil)", repo.setSentimentLabel, repo.setSentimentScore)
	}
}

func TestFeedbackRecordsService_SetSentiment_RejectsInvalidLabelAndMissingScore(t *testing.T) {
	invalid := models.SentimentValue("furious")
	valid := models.SentimentNeutral
	score := 0.0

	t.Run("invalid label is rejected before the repo", func(t *testing.T) {
		repo := &mockFeedbackRecordsRepo{}
		svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

		if err := svc.SetSentiment(context.Background(), uuid.New(), &invalid, &score, nil); !errors.Is(err, ErrInvalidSentimentLabel) {
			t.Fatalf("err = %v, want ErrInvalidSentimentLabel", err)
		}

		if repo.setSentimentCalled {
			t.Fatal("an invalid label must not reach the repo")
		}
	})

	t.Run("a label without a score is rejected", func(t *testing.T) {
		repo := &mockFeedbackRecordsRepo{}
		svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

		if err := svc.SetSentiment(context.Background(), uuid.New(), &valid, nil, nil); !errors.Is(err, ErrSentimentScoreRequired) {
			t.Fatalf("err = %v, want ErrSentimentScoreRequired", err)
		}

		if repo.setSentimentCalled {
			t.Fatal("a label without a score must not reach the repo")
		}
	})
}

func TestFeedbackRecordsService_SetEmotions_Persists(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	emotions := []models.EmotionValue{models.EmotionJoy, models.EmotionSurprise}

	if err := svc.SetEmotions(context.Background(), uuid.New(), emotions, nil); err != nil {
		t.Fatalf("SetEmotions() error = %v", err)
	}

	if got := repo.setEmotionsLabels; !repo.setEmotionsCalled || len(got) != 2 ||
		got[0] != models.EmotionJoy || got[1] != models.EmotionSurprise {
		t.Fatalf("repo got %v (called=%v), want [joy surprise]", got, repo.setEmotionsCalled)
	}
}

func TestFeedbackRecordsService_SetEmotions_ClearsWithEmpty(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	// An empty set (the "no emotion detected" worker path) clears rather than writing {}.
	if err := svc.SetEmotions(context.Background(), uuid.New(), []models.EmotionValue{}, nil); err != nil {
		t.Fatalf("SetEmotions(clear) error = %v", err)
	}

	if !repo.setEmotionsCalled {
		t.Fatal("clearing must still write (nulls the column)")
	}

	if repo.setEmotionsLabels != nil {
		t.Fatalf("clear passed %v, want nil (an empty set clears)", repo.setEmotionsLabels)
	}
}

func TestFeedbackRecordsService_SetEmotions_RejectsInvalidLabel(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	emotions := []models.EmotionValue{models.EmotionJoy, models.EmotionValue("ecstatic")}

	if err := svc.SetEmotions(context.Background(), uuid.New(), emotions, nil); !errors.Is(err, ErrInvalidEmotionLabel) {
		t.Fatalf("err = %v, want ErrInvalidEmotionLabel", err)
	}

	if repo.setEmotionsCalled {
		t.Fatal("an invalid label must not reach the repo")
	}
}

func TestFeedbackRecordsService_BackfillTranslationsForTenant(t *testing.T) {
	firstID := uuid.New()
	secondID := uuid.New()
	repo := &mockFeedbackRecordsRepo{
		tenantBackfillTargets: []models.TranslationBackfillTarget{
			{FeedbackRecordID: firstID, TargetLang: "de-DE"},
			{FeedbackRecordID: secondID, TargetLang: "de-DE"},
		},
	}
	inserter := &mockTranslationInserter{}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	enqueued, err := svc.BackfillTranslationsForTenant(context.Background(), inserter, TranslationsQueueName, 3, "org-1", "run-1")
	if err != nil {
		t.Fatalf("BackfillTranslationsForTenant() error = %v", err)
	}

	if enqueued != 2 || len(inserter.calls) != 2 {
		t.Fatalf("enqueued=%d calls=%d, want 2/2", enqueued, len(inserter.calls))
	}

	if inserter.calls[0].FeedbackRecordID != firstID ||
		inserter.calls[0].TargetLang != "de-DE" || inserter.calls[0].ValueTextHash != "backfill:run-1" {
		t.Fatalf("first job = %+v, want firstID/de-DE/backfill:run-1", inserter.calls[0])
	}
}

func TestFeedbackRecordsService_BackfillTranslationsForTenant_RepoError(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{tenantBackfillErr: errors.New("db down")}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	_, err := svc.BackfillTranslationsForTenant(
		context.Background(), &mockTranslationInserter{}, TranslationsQueueName, 3, "org-1", "run-1")
	if err == nil {
		t.Fatal("BackfillTranslationsForTenant() = nil error, want repo error")
	}
}

func TestFeedbackRecordsService_BackfillTranslations(t *testing.T) {
	id1 := uuid.Must(uuid.NewV7())
	id2 := uuid.Must(uuid.NewV7())
	repo := &mockFeedbackRecordsRepo{
		translationBackfillTargets: []models.TranslationBackfillTarget{
			{FeedbackRecordID: id1, TargetLang: "de-DE"},
			{FeedbackRecordID: id2, TargetLang: "fr-FR"},
		},
	}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")
	inserter := &mockTranslationInserter{}

	enqueued, err := svc.BackfillTranslations(context.Background(), inserter, TranslationsQueueName, 3, "run-1")
	if err != nil {
		t.Fatalf("BackfillTranslations() error = %v", err)
	}

	if enqueued != 2 || len(inserter.calls) != 2 {
		t.Fatalf("enqueued = %d, inserter calls = %d, want 2 and 2", enqueued, len(inserter.calls))
	}

	first := inserter.calls[0]
	if first.FeedbackRecordID != id1 || first.TargetLang != "de-DE" || first.ValueTextHash != "backfill:run-1" {
		t.Fatalf("first job = %+v, want {%s de-DE backfill:run-1}", first, id1)
	}
}

func TestFeedbackRecordsService_BackfillTranslations_RepoError(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{translationBackfillErr: errors.New("boom")}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	_, err := svc.BackfillTranslations(context.Background(), &mockTranslationInserter{}, TranslationsQueueName, 3, "run-1")
	if err == nil {
		t.Fatal("BackfillTranslations() = nil, want the repo error propagated")
	}
}

func TestFeedbackRecordsService_BackfillSentiment(t *testing.T) {
	id1 := uuid.Must(uuid.NewV7())
	id2 := uuid.Must(uuid.NewV7())
	repo := &mockFeedbackRecordsRepo{sentimentBackfillTargets: []uuid.UUID{id1, id2}}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")
	inserter := &recordingInserter{}

	enqueued, err := svc.BackfillSentiment(context.Background(), inserter, SentimentsQueueName, 3, "run-1")
	if err != nil {
		t.Fatalf("BackfillSentiment() error = %v", err)
	}

	if enqueued != 2 || len(inserter.args) != 2 {
		t.Fatalf("enqueued=%d calls=%d, want 2/2", enqueued, len(inserter.args))
	}

	first, ok := inserter.args[0].(FeedbackSentimentArgs)
	if !ok {
		t.Fatalf("first job type = %T, want FeedbackSentimentArgs", inserter.args[0])
	}

	if first.FeedbackRecordID != id1 || first.ValueTextHash != "backfill:run-1" {
		t.Fatalf("first job = %+v, want {%s backfill:run-1}", first, id1)
	}

	// Backfill jobs dedupe by (record, run) within the window.
	if !inserter.opts[0].UniqueOpts.ByArgs || inserter.opts[0].UniqueOpts.ByPeriod != classifyBackfillUniquePeriod {
		t.Fatalf("insert opts UniqueOpts = %+v, want ByArgs + classifyBackfillUniquePeriod", inserter.opts[0].UniqueOpts)
	}
}

func TestFeedbackRecordsService_BackfillSentiment_RepoError(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{sentimentBackfillErr: errors.New("db down")}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	if _, err := svc.BackfillSentiment(context.Background(), &recordingInserter{}, SentimentsQueueName, 3, "run-1"); err == nil {
		t.Fatal("BackfillSentiment() = nil error, want the repo error propagated")
	}
}

func TestFeedbackRecordsService_BackfillEmotions(t *testing.T) {
	id1 := uuid.Must(uuid.NewV7())
	id2 := uuid.Must(uuid.NewV7())
	repo := &mockFeedbackRecordsRepo{emotionsBackfillTargets: []uuid.UUID{id1, id2}}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")
	inserter := &recordingInserter{}

	enqueued, err := svc.BackfillEmotions(context.Background(), inserter, EmotionsQueueName, 3, "run-1")
	if err != nil {
		t.Fatalf("BackfillEmotions() error = %v", err)
	}

	if enqueued != 2 || len(inserter.args) != 2 {
		t.Fatalf("enqueued=%d calls=%d, want 2/2", enqueued, len(inserter.args))
	}

	first, ok := inserter.args[0].(FeedbackEmotionsArgs)
	if !ok {
		t.Fatalf("first job type = %T, want FeedbackEmotionsArgs", inserter.args[0])
	}

	if first.FeedbackRecordID != id1 || first.ValueTextHash != "backfill:run-1" {
		t.Fatalf("first job = %+v, want {%s backfill:run-1}", first, id1)
	}
}

func TestFeedbackRecordsService_BackfillEmotions_RepoError(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{emotionsBackfillErr: errors.New("boom")}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	if _, err := svc.BackfillEmotions(context.Background(), &recordingInserter{}, EmotionsQueueName, 3, "run-1"); err == nil {
		t.Fatal("BackfillEmotions() = nil, want the repo error propagated")
	}
}

func assertDeletedEventDataAt(
	t *testing.T,
	publisher *capturePublisher,
	index int,
	eventType datatypes.EventType,
	tenantID string,
	ids []uuid.UUID,
) {
	t.Helper()

	if publisher.callCount <= index {
		t.Fatalf("published %d events, want event at index %d", publisher.callCount, index)
	}

	event := publisher.events[index]
	if event.eventType != eventType {
		t.Fatalf("published event type = %s, want %s", event.eventType, eventType)
	}

	data, ok := event.data.(models.DeletedIDsEventData)
	if !ok {
		t.Fatalf("published data type = %T, want DeletedIDsEventData", event.data)
	}

	if data.TenantID != tenantID {
		t.Errorf("TenantID = %q, want %q", data.TenantID, tenantID)
	}

	if len(data.IDs) != len(ids) {
		t.Fatalf("IDs length = %d, want %d", len(data.IDs), len(ids))
	}

	for i := range ids {
		if data.IDs[i] != ids[i] {
			t.Errorf("IDs[%d] = %v, want %v", i, data.IDs[i], ids[i])
		}
	}
}

func assertDeletedEventData(
	t *testing.T, publisher *capturePublisher, eventType datatypes.EventType, tenantID string, ids []uuid.UUID,
) {
	t.Helper()

	if publisher.callCount != 1 || publisher.eventType != eventType {
		t.Fatalf("published event = (%d, %s), want one %s", publisher.callCount, publisher.eventType, eventType)
	}

	data, ok := publisher.data.(models.DeletedIDsEventData)
	if !ok {
		t.Fatalf("published data type = %T, want DeletedIDsEventData", publisher.data)
	}

	if data.TenantID != tenantID {
		t.Errorf("TenantID = %q, want %q", data.TenantID, tenantID)
	}

	if len(data.IDs) != len(ids) {
		t.Fatalf("IDs length = %d, want %d", len(data.IDs), len(ids))
	}

	for i := range ids {
		if data.IDs[i] != ids[i] {
			t.Errorf("IDs[%d] = %v, want %v", i, data.IDs[i], ids[i])
		}
	}
}

// TestFeedbackRecordsService_UpdateFeedbackRecord_IdempotentResendPublishesNoEvent locks the
// comparison-based event contract: a PATCH whose set fields all equal the record's current values
// (an integration idempotently re-sending state) publishes NO update event — so webhooks are not
// re-fired and no enrichment re-runs on unchanged content.
func TestFeedbackRecordsService_UpdateFeedbackRecord_IdempotentResendPublishesNoEvent(t *testing.T) {
	text := "same text"
	current := &models.FeedbackRecord{
		ID:        uuid.Must(uuid.NewV7()),
		FieldType: models.FieldTypeText,
		ValueText: &text,
	}
	repo := &mockFeedbackRecordsRepo{record: current}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	resend := "same text"

	_, err := svc.UpdateFeedbackRecord(context.Background(), current.ID, &models.UpdateFeedbackRecordRequest{
		ValueText: &resend,
	})
	if err != nil {
		t.Fatalf("UpdateFeedbackRecord() error = %v", err)
	}

	if publisher.callCount != 0 {
		t.Fatalf("published %d event(s) for an idempotent re-send, want 0", publisher.callCount)
	}
}

// TestFeedbackRecordsService_UpdateFeedbackRecord_RealChangePublishesChangedFields locks the
// complement: a PATCH that actually changes a field publishes the update event carrying exactly
// the fields that changed.
func TestFeedbackRecordsService_UpdateFeedbackRecord_RealChangePublishesChangedFields(t *testing.T) {
	oldText := "old text"
	lang := "en"
	current := &models.FeedbackRecord{
		ID:        uuid.Must(uuid.NewV7()),
		FieldType: models.FieldTypeText,
		ValueText: &oldText,
		Language:  &lang,
	}
	repo := &mockFeedbackRecordsRepo{record: current}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	newText := "new text"
	sameLang := "en"

	_, err := svc.UpdateFeedbackRecord(context.Background(), current.ID, &models.UpdateFeedbackRecordRequest{
		ValueText: &newText,
		Language:  &sameLang, // present but unchanged: must not appear in ChangedFields
	})
	if err != nil {
		t.Fatalf("UpdateFeedbackRecord() error = %v", err)
	}

	if publisher.callCount != 1 || publisher.eventType != datatypes.FeedbackRecordUpdated {
		t.Fatalf("published (%d, %s), want one feedback_record.updated", publisher.callCount, publisher.eventType)
	}

	if len(publisher.changedFields) != 1 || publisher.changedFields[0] != "value_text" {
		t.Fatalf("changedFields = %v, want [value_text] (only what actually changed)", publisher.changedFields)
	}
}

// TestFeedbackRecordsService_UpdateFeedbackRecord_NullClearPublishesOnlyOnRealChange pins the event
// rule for the RFC 7396 members (ENG-8151): an explicit null over a stored value publishes
// feedback_record.updated naming that field, and the same null over an already-NULL column — a
// repeat clear — publishes nothing.
func TestFeedbackRecordsService_UpdateFeedbackRecord_NullClearPublishesOnlyOnRealChange(t *testing.T) {
	clearValueID := &models.UpdateFeedbackRecordRequest{ValueID: models.OptionalNull[string]()}

	t.Run("clearing a stored value publishes it", func(t *testing.T) {
		stored := "opt_a"
		previous := &models.FeedbackRecord{ID: uuid.Must(uuid.NewV7()), FieldType: models.FieldTypeCategorical, ValueID: &stored}
		updated := &models.FeedbackRecord{ID: previous.ID, FieldType: models.FieldTypeCategorical}
		publisher := &capturePublisher{}
		svc := NewFeedbackRecordsService(
			&mockFeedbackRecordsRepo{record: updated, previousRecord: previous}, nil, "", publisher, nil, "", 0, "")

		if _, err := svc.UpdateFeedbackRecord(context.Background(), previous.ID, clearValueID); err != nil {
			t.Fatalf("UpdateFeedbackRecord() error = %v", err)
		}

		if publisher.callCount != 1 || publisher.eventType != datatypes.FeedbackRecordUpdated {
			t.Fatalf("published (%d, %s), want one feedback_record.updated", publisher.callCount, publisher.eventType)
		}

		if len(publisher.changedFields) != 1 || publisher.changedFields[0] != "value_id" {
			t.Fatalf("changedFields = %v, want [value_id]", publisher.changedFields)
		}
	})

	t.Run("clearing an already-NULL value publishes nothing", func(t *testing.T) {
		current := &models.FeedbackRecord{ID: uuid.Must(uuid.NewV7()), FieldType: models.FieldTypeCategorical}
		publisher := &capturePublisher{}
		svc := NewFeedbackRecordsService(&mockFeedbackRecordsRepo{record: current}, nil, "", publisher, nil, "", 0, "")

		if _, err := svc.UpdateFeedbackRecord(context.Background(), current.ID, clearValueID); err != nil {
			t.Fatalf("UpdateFeedbackRecord() error = %v", err)
		}

		if publisher.callCount != 0 {
			t.Fatalf("published %d event(s) for a repeat clear, want 0", publisher.callCount)
		}
	})
}

type mockClearMetrics struct{ cleared []string }

func (m *mockClearMetrics) RecordOutputCleared(_ context.Context, output string) {
	m.cleared = append(m.cleared, output)
}

// TestFeedbackRecordsService_UpdateFeedbackRecord_RecordsClearedEnrichmentMetric locks that a
// value_text edit which nulls a derived output records the eager-clear counter for that output.
func TestFeedbackRecordsService_UpdateFeedbackRecord_RecordsClearedEnrichmentMetric(t *testing.T) {
	newText := "brand new text"
	sentiment := models.SentimentPositive
	score := 0.8

	// updated row: sentiment cleared; previous row: sentiment was set → eager-clear nulled it.
	updated := &models.FeedbackRecord{ID: uuid.Must(uuid.NewV7()), FieldType: models.FieldTypeText, ValueText: &newText}
	previous := &models.FeedbackRecord{
		ID: updated.ID, FieldType: models.FieldTypeText, ValueText: &newText,
		Sentiment: &sentiment, SentimentScore: &score,
	}

	repo := &mockFeedbackRecordsRepo{record: updated, previousRecord: previous}
	clearMetrics := &mockClearMetrics{}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")
	svc.SetEnrichmentClearMetrics(clearMetrics)

	_, err := svc.UpdateFeedbackRecord(context.Background(), updated.ID, &models.UpdateFeedbackRecordRequest{ValueText: &newText})
	if err != nil {
		t.Fatalf("UpdateFeedbackRecord() error = %v", err)
	}

	if len(clearMetrics.cleared) != 1 || clearMetrics.cleared[0] != "sentiment" {
		t.Fatalf("cleared outputs recorded = %v, want [sentiment]", clearMetrics.cleared)
	}
}

// TestFeedbackRecordsService_BackfillTranslations_CountsUniqueSkipsSeparately locks the truthful
// enqueue accounting: a unique-skipped duplicate is not reported as enqueued.
func TestFeedbackRecordsService_BackfillTranslations_CountsUniqueSkipsSeparately(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{translationBackfillTargets: []models.TranslationBackfillTarget{
		{FeedbackRecordID: uuid.Must(uuid.NewV7()), TargetLang: "de-DE"},
		{FeedbackRecordID: uuid.Must(uuid.NewV7()), TargetLang: "de-DE"},
	}}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	inserter := &mockTranslationInserter{skipEvery: 2} // every 2nd insert reports UniqueSkippedAsDuplicate

	enqueued, err := svc.BackfillTranslations(context.Background(), inserter, TranslationsQueueName, 3, "run-1")
	if err != nil {
		t.Fatalf("BackfillTranslations() error = %v", err)
	}

	if enqueued != 1 {
		t.Fatalf("enqueued = %d, want 1 (the duplicate is skipped, not counted)", enqueued)
	}
}

// newListTestService builds a service with only the repository wired, matching the constructor
// call the other tests in this file use.
func newListTestService(repo *mockFeedbackRecordsRepo) *FeedbackRecordsService {
	return NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")
}

// listPage returns two records whose collected_at and created_at deliberately disagree, so a
// cursor built from the wrong column is visible in the assertions.
func listPage() []models.FeedbackRecord {
	first := models.FeedbackRecord{
		ID:          uuid.MustParse("018e1234-0000-7000-8000-000000000001"),
		CollectedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		CreatedAt:   time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
		UpdatedAt:   time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC),
	}
	last := models.FeedbackRecord{
		ID:          uuid.MustParse("018e1234-0000-7000-8000-000000000002"),
		CollectedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		CreatedAt:   time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		UpdatedAt:   time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
	}

	return []models.FeedbackRecord{first, last}
}

// TestListFeedbackRecords_AppliesSortDefaults verifies the service resolves the ordering before
// delegating, so the repository and the cursor encoder see the same values.
func TestListFeedbackRecords_AppliesSortDefaults(t *testing.T) {
	tenant := "org-123"
	repo := &mockFeedbackRecordsRepo{listRecords: listPage()}

	_, err := newListTestService(repo).ListFeedbackRecords(
		context.Background(), &models.ListFeedbackRecordsFilters{TenantID: &tenant},
	)
	if err != nil {
		t.Fatalf("ListFeedbackRecords() error = %v, want nil", err)
	}

	if repo.listFilters.Sort != models.SortFieldCollectedAt || repo.listFilters.Order != models.SortOrderDesc {
		t.Fatalf("repository saw sort (%q, %q), want the defaults (collected_at, desc)",
			repo.listFilters.Sort, repo.listFilters.Order)
	}
}

// TestListFeedbackRecords_NextCursorBoundsTheSortColumn is the test that catches SortValue and
// resolveListOrdering drifting apart: under sort=created_at the cursor must carry the last row's
// created_at, not its collected_at, or the next page's keyset predicate compares a value from one
// column against another.
func TestListFeedbackRecords_NextCursorBoundsTheSortColumn(t *testing.T) {
	tenant := "org-123"
	page := listPage()
	last := page[len(page)-1]

	tests := []struct {
		name  string
		sort  models.SortField
		order models.SortOrder
		want  time.Time
	}{
		{name: "collected_at", sort: models.SortFieldCollectedAt, order: models.SortOrderDesc, want: last.CollectedAt},
		{name: "created_at", sort: models.SortFieldCreatedAt, order: models.SortOrderAsc, want: last.CreatedAt},
		{name: "updated_at", sort: models.SortFieldUpdatedAt, order: models.SortOrderAsc, want: last.UpdatedAt},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &mockFeedbackRecordsRepo{listRecords: page, listHasMore: true}

			resp, err := newListTestService(repo).ListFeedbackRecords(
				context.Background(),
				&models.ListFeedbackRecordsFilters{TenantID: &tenant, Limit: 1, Sort: tt.sort, Order: tt.order},
			)
			if err != nil {
				t.Fatalf("ListFeedbackRecords() error = %v, want nil", err)
			}

			key, err := cursor.DecodeKey(resp.NextCursor)
			if err != nil {
				t.Fatalf("DecodeKey(next_cursor) error = %v, want nil", err)
			}

			if !key.Timestamp.Equal(tt.want) {
				t.Fatalf("next_cursor bounds %v, want the last row's %s (%v)", key.Timestamp, tt.sort, tt.want)
			}

			if key.Sort != string(tt.sort) || key.Order != string(tt.order) {
				t.Fatalf("next_cursor records ordering (%q, %q), want (%q, %q)", key.Sort, key.Order, tt.sort, tt.order)
			}
		})
	}
}

// TestListFeedbackRecords_RejectsCursorFromAnotherOrdering covers the guard, and its companion
// case: a cursor issued before sort control recorded no ordering and must stay usable.
func TestListFeedbackRecords_RejectsCursorFromAnotherOrdering(t *testing.T) {
	tenant := "org-123"
	issued := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	id := uuid.MustParse("018e1234-0000-7000-8000-000000000009")

	t.Run("mismatched ordering is refused", func(t *testing.T) {
		encoded, err := cursor.EncodeKey(cursor.Key{Timestamp: issued, ID: id, Sort: "collected_at", Order: "desc"})
		if err != nil {
			t.Fatalf("EncodeKey() error = %v, want nil", err)
		}

		repo := &mockFeedbackRecordsRepo{listRecords: listPage()}

		_, err = newListTestService(repo).ListFeedbackRecords(context.Background(),
			&models.ListFeedbackRecordsFilters{TenantID: &tenant, Cursor: encoded, Sort: models.SortFieldCreatedAt})
		if !errors.Is(err, cursor.ErrCursorSortMismatch) {
			t.Fatalf("ListFeedbackRecords() error = %v, want ErrCursorSortMismatch", err)
		}

		if repo.listCursorCalled {
			t.Fatal("the repository was queried with a cursor from a different ordering")
		}
	})

	// A cursor issued before sort control holds a collected_at DESC position. Accepting it under
	// created_at would bind that timestamp to the wrong keyset column and silently skip or repeat
	// rows, so it is refused just like an explicitly-tagged mismatch.
	t.Run("a legacy cursor is refused under a non-default ordering", func(t *testing.T) {
		encoded, err := cursor.Encode(issued, id)
		if err != nil {
			t.Fatalf("Encode() error = %v, want nil", err)
		}

		repo := &mockFeedbackRecordsRepo{listRecords: listPage()}

		_, err = newListTestService(repo).ListFeedbackRecords(context.Background(),
			&models.ListFeedbackRecordsFilters{
				TenantID: &tenant, Cursor: encoded,
				Sort: models.SortFieldCreatedAt, Order: models.SortOrderAsc,
			})
		if !errors.Is(err, cursor.ErrCursorSortMismatch) {
			t.Fatalf("ListFeedbackRecords() error = %v, want ErrCursorSortMismatch", err)
		}

		if repo.listCursorCalled {
			t.Fatal("the repository was queried with a legacy cursor under a non-default ordering")
		}
	})

	t.Run("a legacy cursor still works on the default ordering", func(t *testing.T) {
		encoded, err := cursor.Encode(issued, id)
		if err != nil {
			t.Fatalf("Encode() error = %v, want nil", err)
		}

		repo := &mockFeedbackRecordsRepo{listRecords: listPage()}

		if _, err = newListTestService(repo).ListFeedbackRecords(context.Background(),
			&models.ListFeedbackRecordsFilters{TenantID: &tenant, Cursor: encoded}); err != nil {
			t.Fatalf("ListFeedbackRecords() error = %v, want nil", err)
		}

		if !repo.listCursorCalled || !repo.listCursorValue.Equal(issued) || repo.listCursorID != id {
			t.Fatalf("repository saw cursor (%v, %v), want (%v, %v)",
				repo.listCursorValue, repo.listCursorID, issued, id)
		}
	})
}

// TestListFeedbackRecords_PaginationInvariantViolation covers the guard on the last-row index.
// A repository reporting "there is another page" while returning no rows is a contract violation,
// and it must surface as an error rather than panicking on records[-1] in the request goroutine.
func TestListFeedbackRecords_PaginationInvariantViolation(t *testing.T) {
	tenant := "org-123"
	repo := &mockFeedbackRecordsRepo{listRecords: nil, listHasMore: true}

	_, err := newListTestService(repo).ListFeedbackRecords(
		context.Background(), &models.ListFeedbackRecordsFilters{TenantID: &tenant},
	)
	if !errors.Is(err, ErrPaginationInvariantViolated) {
		t.Fatalf("ListFeedbackRecords() error = %v, want ErrPaginationInvariantViolated", err)
	}
}

// TestFeedbackRecordsService_CreateTakesTheTransactionOnlyWhenEmbeddingsAreOwed: a record with no
// embeddable text (a number, a boolean, a date) keeps the single-statement insert; one with text
// takes the transaction that carries its jobs.
func TestFeedbackRecordsService_CreateTakesTheTransactionOnlyWhenEmbeddingsAreOwed(t *testing.T) {
	inserter := &mockEmbeddingInserter{}
	repo := &mockFeedbackRecordsRepo{}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")
	svc.SetEmbeddingEnqueuer(NewEmbeddingEnqueuer(inserter, NewEmbeddingJobBuilder("raw-model", "embeddings", 3, "", 0, nil)))

	blank := "   "
	for _, valueText := range []*string{nil, &blank} {
		if _, err := svc.CreateFeedbackRecord(context.Background(), &models.CreateFeedbackRecordRequest{
			TenantID: "tenant", FieldType: models.FieldTypeNumber, ValueText: valueText,
		}); err != nil {
			t.Fatalf("CreateFeedbackRecord() error = %v", err)
		}

		if repo.createHookSet {
			t.Fatalf("no text, no embedding owed: the create must not take the transaction")
		}
	}

	// Text decides, not the field type: a number record that carries text is embedded like any other.
	for _, fieldType := range []models.FieldType{models.FieldTypeCategorical, models.FieldTypeNumber} {
		inserter := &mockEmbeddingInserter{}
		repo := &mockFeedbackRecordsRepo{}
		svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")
		svc.SetEmbeddingEnqueuer(
			NewEmbeddingEnqueuer(inserter, NewEmbeddingJobBuilder("raw-model", "embeddings", 3, "", 0, nil)))

		text := "Great"
		if _, err := svc.CreateFeedbackRecord(context.Background(), &models.CreateFeedbackRecordRequest{
			TenantID: "tenant", FieldType: fieldType, ValueText: &text,
		}); err != nil {
			t.Fatalf("CreateFeedbackRecord(%s) error = %v", fieldType, err)
		}

		if !repo.createHookSet || len(inserter.insertCalls) != 1 {
			t.Fatalf("%s: hook set = %v, jobs = %d; want the transaction and one job",
				fieldType, repo.createHookSet, len(inserter.insertCalls))
		}
	}
}

func batchItem(submissionID, fieldID string) models.BatchCreateFeedbackRecordItem {
	text := "hello"

	return models.BatchCreateFeedbackRecordItem{
		SourceType: "formbricks", FieldID: fieldID, FieldType: models.FieldTypeText,
		SubmissionID: submissionID, ValueText: &text,
	}
}

func TestFeedbackRecordsService_CreateFeedbackRecordsBatch_ReportsCreatedAndDuplicatesInOrder(t *testing.T) {
	ctx := context.Background()
	existing := &models.FeedbackRecord{ID: uuid.Must(uuid.NewV7()), TenantID: "org-123", SubmissionID: "s1", FieldID: "f2"}
	repo := &mockFeedbackRecordsRepo{createBatchDuplicates: map[int]*models.FeedbackRecord{1: existing}}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	resp, err := svc.CreateFeedbackRecordsBatch(ctx, " org-123 ", []models.BatchCreateFeedbackRecordItem{
		batchItem("s1", "f1"), batchItem("s1", "f2"), batchItem("s2", "f1"),
	})
	if err != nil {
		t.Fatalf("CreateFeedbackRecordsBatch() error = %v", err)
	}

	if repo.createBatchTenantID != "org-123" {
		t.Fatalf("repo tenantID = %q, want org-123", repo.createBatchTenantID)
	}

	for i, req := range repo.createBatchReqs {
		if req.TenantID != "org-123" {
			t.Fatalf("request %d TenantID = %q, want org-123", i, req.TenantID)
		}
	}

	if resp.CreatedCount != 2 || resp.DuplicateCount != 1 || len(resp.Results) != 3 {
		t.Fatalf("counts = (%d created, %d duplicate, %d results), want (2, 1, 3)",
			resp.CreatedCount, resp.DuplicateCount, len(resp.Results))
	}

	wantStatuses := []models.BatchCreateStatus{
		models.BatchCreateStatusCreated, models.BatchCreateStatusDuplicate, models.BatchCreateStatusCreated,
	}
	for i, want := range wantStatuses {
		if resp.Results[i].Status != want {
			t.Fatalf("results[%d].status = %q, want %q", i, resp.Results[i].Status, want)
		}
	}

	if resp.Results[1].Record != existing {
		t.Fatal("duplicate result must carry the existing record")
	}

	// One feedback_record.created per created record, none for the duplicate.
	if publisher.callCount != 2 {
		t.Fatalf("published %d events, want 2", publisher.callCount)
	}

	for i, event := range publisher.events {
		if event.eventType != datatypes.FeedbackRecordCreated {
			t.Fatalf("event %d type = %s, want feedback_record.created", i, event.eventType)
		}

		if event.data == any(existing) {
			t.Fatal("an event was published for the duplicate")
		}
	}
}

func TestFeedbackRecordsService_CreateFeedbackRecordsBatch_RejectsDuplicateKeysWithinBatch(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{}
	svc := NewFeedbackRecordsService(repo, nil, "", &capturePublisher{}, nil, "", 0, "")

	_, err := svc.CreateFeedbackRecordsBatch(context.Background(), "org-123", []models.BatchCreateFeedbackRecordItem{
		batchItem("s1", "f1"), batchItem("s2", "f1"), batchItem("s1", "f1"),
	})

	validationErr, ok := errors.AsType[*huberrors.ValidationError](err)
	if !ok {
		t.Fatalf("error = %v, want a validation error", err)
	}

	if validationErr.Field != "records[2].field_id" {
		t.Fatalf("field = %q, want records[2].field_id", validationErr.Field)
	}

	if repo.createBatchCalled {
		t.Fatal("repository was called for an invalid batch")
	}
}

func TestFeedbackRecordsService_CreateFeedbackRecordsBatch_RejectsBadSizeAndTenant(t *testing.T) {
	tooMany := make([]models.BatchCreateFeedbackRecordItem, models.MaxBatchCreateFeedbackRecords+1)
	for i := range tooMany {
		tooMany[i] = batchItem(fmt.Sprintf("s%d", i), "f")
	}

	cases := map[string]struct {
		tenantID string
		items    []models.BatchCreateFeedbackRecordItem
	}{
		"empty":        {tenantID: "org-123"},
		"too many":     {tenantID: "org-123", items: tooMany},
		"blank tenant": {tenantID: "  ", items: []models.BatchCreateFeedbackRecordItem{batchItem("s", "f")}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo := &mockFeedbackRecordsRepo{}
			svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

			_, err := svc.CreateFeedbackRecordsBatch(context.Background(), tc.tenantID, tc.items)

			if _, ok := errors.AsType[*huberrors.ValidationError](err); !ok {
				t.Fatalf("error = %v, want a validation error", err)
			}

			if repo.createBatchCalled {
				t.Fatal("repository was called for an invalid batch")
			}
		})
	}
}

func TestFeedbackRecordsService_CreateFeedbackRecordsBatch_RepoErrorPublishesNothing(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{createBatchErr: huberrors.NewTenantWriteConflictError("purging")}
	publisher := &capturePublisher{}
	svc := NewFeedbackRecordsService(repo, nil, "", publisher, nil, "", 0, "")

	_, err := svc.CreateFeedbackRecordsBatch(context.Background(), "org-123",
		[]models.BatchCreateFeedbackRecordItem{batchItem("s1", "f1")})

	if _, ok := errors.AsType[*huberrors.TenantWriteConflictError](err); !ok {
		t.Fatalf("error = %v, want the tenant write conflict", err)
	}

	if publisher.callCount != 0 {
		t.Fatalf("published %d events after a failed batch, want 0", publisher.callCount)
	}
}

func TestFeedbackRecordsService_CreateFeedbackRecordsBatch_CapsMetadataPerRecord(t *testing.T) {
	repo := &mockFeedbackRecordsRepo{}
	svc := NewFeedbackRecordsService(repo, nil, "", nil, nil, "", 0, "")

	atLimit := batchItem("s1", "f1")
	atLimit.Metadata = []byte(`{"a":"` + strings.Repeat("x", models.MaxBatchCreateMetadataBytes-8) + `"}`)
	overLimit := batchItem("s1", "f2")
	overLimit.Metadata = []byte(`{"a":"` + strings.Repeat("x", models.MaxBatchCreateMetadataBytes-7) + `"}`)

	if _, err := svc.CreateFeedbackRecordsBatch(context.Background(), "org-123",
		[]models.BatchCreateFeedbackRecordItem{atLimit}); err != nil {
		t.Fatalf("metadata at the limit rejected: %v", err)
	}

	_, err := svc.CreateFeedbackRecordsBatch(context.Background(), "org-123",
		[]models.BatchCreateFeedbackRecordItem{atLimit, overLimit})

	validationErr, ok := errors.AsType[*huberrors.ValidationError](err)
	if !ok || validationErr.Field != "records[1].metadata" {
		t.Fatalf("error = %v, want a validation error on records[1].metadata", err)
	}
}
