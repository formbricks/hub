package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// mockFeedbackRecordsService mocks FeedbackRecordsService for handler tests.
type mockFeedbackRecordsService struct {
	countFunc       func(ctx context.Context, filters *models.ListFeedbackRecordsFilters) (int, error)
	createFunc      func(ctx context.Context, req *models.CreateFeedbackRecordRequest) (*models.FeedbackRecord, error)
	createBatchFunc func(
		ctx context.Context, tenantID string, items []models.BatchCreateFeedbackRecordItem,
	) (*models.BatchCreateFeedbackRecordsResponse, error)
	deleteByIDsFunc  func(ctx context.Context, tenantID string, ids []uuid.UUID) ([]uuid.UUID, error)
	deleteByUserFunc func(ctx context.Context, filters *models.DeleteFeedbackRecordsByUserFilters) (int, error)
	getFunc          func(ctx context.Context, id uuid.UUID) (*models.FeedbackRecord, error)
	updateFunc       func(ctx context.Context, id uuid.UUID, req *models.UpdateFeedbackRecordRequest) (*models.FeedbackRecord, error)
}

func (m *mockFeedbackRecordsService) CreateFeedbackRecord(
	ctx context.Context, req *models.CreateFeedbackRecordRequest,
) (*models.FeedbackRecord, error) {
	if m.createFunc != nil {
		return m.createFunc(ctx, req)
	}

	return nil, nil
}

func (m *mockFeedbackRecordsService) CreateFeedbackRecordsBatch(
	ctx context.Context, tenantID string, items []models.BatchCreateFeedbackRecordItem,
) (*models.BatchCreateFeedbackRecordsResponse, error) {
	if m.createBatchFunc != nil {
		return m.createBatchFunc(ctx, tenantID, items)
	}

	return &models.BatchCreateFeedbackRecordsResponse{}, nil
}

func (m *mockFeedbackRecordsService) GetFeedbackRecord(ctx context.Context, id uuid.UUID) (*models.FeedbackRecord, error) {
	if m.getFunc != nil {
		return m.getFunc(ctx, id)
	}

	return nil, nil
}

type mockFeedbackRecordTaxonomyService struct {
	getFunc func(ctx context.Context, id uuid.UUID, tenantID string) (*models.FeedbackRecordTaxonomyResponse, error)
}

func (m *mockFeedbackRecordTaxonomyService) GetFeedbackRecordTaxonomy(
	ctx context.Context, id uuid.UUID, tenantID string,
) (*models.FeedbackRecordTaxonomyResponse, error) {
	return m.getFunc(ctx, id, tenantID)
}

func (m *mockFeedbackRecordsService) ListFeedbackRecords(
	context.Context, *models.ListFeedbackRecordsFilters,
) (*models.ListFeedbackRecordsResponse, error) {
	return nil, nil
}

func (m *mockFeedbackRecordsService) UpdateFeedbackRecord(
	ctx context.Context, id uuid.UUID, req *models.UpdateFeedbackRecordRequest,
) (*models.FeedbackRecord, error) {
	if m.updateFunc != nil {
		return m.updateFunc(ctx, id, req)
	}

	return nil, nil
}

func (m *mockFeedbackRecordsService) DeleteFeedbackRecord(context.Context, uuid.UUID) error {
	return nil
}

func (m *mockFeedbackRecordsService) CountFeedbackRecords(
	ctx context.Context, filters *models.ListFeedbackRecordsFilters,
) (int, error) {
	if m.countFunc != nil {
		return m.countFunc(ctx, filters)
	}

	return 0, nil
}

func (m *mockFeedbackRecordsService) DeleteFeedbackRecordsByIDs(
	ctx context.Context, tenantID string, ids []uuid.UUID,
) ([]uuid.UUID, error) {
	if m.deleteByIDsFunc != nil {
		return m.deleteByIDsFunc(ctx, tenantID, ids)
	}

	return nil, nil
}

func (m *mockFeedbackRecordsService) DeleteFeedbackRecordsByUser(
	ctx context.Context, filters *models.DeleteFeedbackRecordsByUserFilters,
) (int, error) {
	if m.deleteByUserFunc != nil {
		return m.deleteByUserFunc(ctx, filters)
	}

	return 0, nil
}

func TestFeedbackRecordsHandler_GetIncludesTaxonomyOnlyOnDetail(t *testing.T) {
	recordID := uuid.New()
	record := &models.FeedbackRecord{ID: recordID, TenantID: "tenant-1"}
	assignment := &models.FeedbackRecordTaxonomyResponse{
		Status: models.FeedbackRecordTaxonomyUnclassified,
		Path:   []models.FeedbackRecordTaxonomyPathNode{},
	}
	service := &mockFeedbackRecordsService{getFunc: func(_ context.Context, id uuid.UUID) (*models.FeedbackRecord, error) {
		assert.Equal(t, recordID, id)

		return record, nil
	}}
	taxonomy := &mockFeedbackRecordTaxonomyService{getFunc: func(
		_ context.Context, id uuid.UUID, tenantID string,
	) (*models.FeedbackRecordTaxonomyResponse, error) {
		assert.Equal(t, recordID, id)
		assert.Equal(t, "tenant-1", tenantID)

		return assignment, nil
	}}
	handler := NewFeedbackRecordsHandler(service, taxonomy)
	request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/feedback-records/"+recordID.String(), http.NoBody)
	request.SetPathValue("id", recordID.String())

	recorder := httptest.NewRecorder()
	handler.Get(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)

	var body map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	assert.Equal(t, "unclassified", body["taxonomy"].(map[string]any)["status"])

	taxonomy.getFunc = func(context.Context, uuid.UUID, string) (*models.FeedbackRecordTaxonomyResponse, error) {
		return nil, errors.New("taxonomy unavailable")
	}
	recorder = httptest.NewRecorder()
	handler.Get(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	assert.Contains(t, body, "taxonomy")
	assert.Nil(t, body["taxonomy"])
}

func TestFeedbackRecordsHandler_List(t *testing.T) {
	t.Run("missing tenant_id returns 400", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://test/v1/feedback-records", http.NoBody)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("invalid since returns validation problem", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet,
			"http://test/v1/feedback-records?tenant_id=org-123&since=not-a-date", http.NoBody)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails

		err := json.Unmarshal(rec.Body.Bytes(), &problem)
		require.NoError(t, err)
		assert.Equal(t, response.CodeValidation, problem.Code)
		require.Len(t, problem.InvalidParams, 1)
		assert.Equal(t, "since", problem.InvalidParams[0].Name)
		assert.Equal(t, "must be in RFC3339 (ISO 8601) format", problem.InvalidParams[0].Reason)
	})
}

func TestFeedbackRecordsHandler_Create(t *testing.T) {
	t.Run("success returns created record", func(t *testing.T) {
		recordID := uuid.Must(uuid.NewV7())
		mock := &mockFeedbackRecordsService{
			createFunc: func(_ context.Context, req *models.CreateFeedbackRecordRequest) (*models.FeedbackRecord, error) {
				assert.Equal(t, "org-123", req.TenantID)

				return &models.FeedbackRecord{
					ID:           recordID,
					SourceType:   req.SourceType,
					FieldID:      req.FieldID,
					FieldType:    req.FieldType,
					TenantID:     req.TenantID,
					SubmissionID: req.SubmissionID,
				}, nil
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(
			context.Background(), http.MethodPost, "http://test/v1/feedback-records", feedbackRecordCreateBody(t, "org-123"),
		)
		rec := httptest.NewRecorder()

		handler.Create(rec, req)

		assert.Equal(t, http.StatusCreated, rec.Code)

		var got models.FeedbackRecord

		err := json.Unmarshal(rec.Body.Bytes(), &got)
		require.NoError(t, err)
		assert.Equal(t, recordID, got.ID)
		assert.Equal(t, "org-123", got.TenantID)
	})

	t.Run("invalid field_type returns field-level problem details", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		body := []byte(`{
			"source_type": "survey",
			"field_id": "q1",
			"field_type": "textt",
			"tenant_id": "tenant-123",
			"submission_id": "submission-123"
		}`)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "http://test/v1/feedback-records", bytes.NewReader(body))
		rec := httptest.NewRecorder()

		handler.Create(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Type"), "application/problem+json")

		var problem response.ProblemDetails

		err := json.Unmarshal(rec.Body.Bytes(), &problem)
		require.NoError(t, err)

		assert.Equal(t, response.ProblemTypeValidation, problem.Type)
		assert.NotEqual(t, "about:blank", problem.Type)
		assert.Equal(t, "Validation Error", problem.Title)
		assert.Equal(t, response.CodeValidation, problem.Code)
		require.Len(t, problem.InvalidParams, 1)
		assert.Equal(t, "field_type", problem.InvalidParams[0].Name)
		assert.Contains(t, problem.InvalidParams[0].Reason, "textt")
		assert.Contains(t, problem.InvalidParams[0].Reason, "text")
		assert.Contains(t, problem.InvalidParams[0].Reason, "date")
	})

	t.Run("service validation error returns bad request", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			createFunc: func(_ context.Context, _ *models.CreateFeedbackRecordRequest) (*models.FeedbackRecord, error) {
				return nil, huberrors.NewValidationError("tenant_id", "tenant_id is required and cannot be empty")
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(
			context.Background(), http.MethodPost, "http://test/v1/feedback-records", feedbackRecordCreateBody(t, "   "),
		)
		rec := httptest.NewRecorder()

		handler.Create(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Type"), "application/problem+json")
	})

	t.Run("service conflict returns conflict", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			createFunc: func(_ context.Context, _ *models.CreateFeedbackRecordRequest) (*models.FeedbackRecord, error) {
				return nil, huberrors.NewConflictError("duplicate feedback record")
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(
			context.Background(), http.MethodPost, "http://test/v1/feedback-records", feedbackRecordCreateBody(t, "org-123"),
		)
		rec := httptest.NewRecorder()

		handler.Create(rec, req)

		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Empty(t, rec.Header().Get("Retry-After"), "a duplicate never succeeds on retry, so no Retry-After")
	})

	t.Run("tenant write conflict returns 409 with Retry-After", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			createFunc: func(_ context.Context, _ *models.CreateFeedbackRecordRequest) (*models.FeedbackRecord, error) {
				return nil, huberrors.NewTenantWriteConflictError("tenant data purge in progress")
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(
			context.Background(), http.MethodPost, "http://test/v1/feedback-records", feedbackRecordCreateBody(t, "org-123"),
		)
		rec := httptest.NewRecorder()

		handler.Create(rec, req)

		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Contains(t, rec.Body.String(), "tenant_write_conflict")
		assert.Equal(t, "5", rec.Header().Get("Retry-After"))
	})
}

func feedbackRecordCreateBody(t *testing.T, tenantID string) *bytes.Reader {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"source_type":   "formbricks",
		"submission_id": "submission-1",
		"tenant_id":     tenantID,
		"field_id":      "feedback",
		"field_type":    "text",
	})
	require.NoError(t, err)

	return bytes.NewReader(body)
}

func TestFeedbackRecordsHandler_DeleteByUser(t *testing.T) {
	t.Run("success returns 200 with deleted_count and message", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByUserFunc: func(_ context.Context, filters *models.DeleteFeedbackRecordsByUserFilters) (int, error) {
				assert.Equal(t, "user-123", filters.UserID)
				assert.Nil(t, filters.TenantID)

				return 3, nil
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodDelete, "http://test/v1/feedback-records?user_id=user-123", http.NoBody)
		rec := httptest.NewRecorder()

		handler.DeleteByUser(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var resp models.DeleteFeedbackRecordsByUserResponse

		err := json.Unmarshal(rec.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.Equal(t, int64(3), resp.DeletedCount)
		assert.Equal(t, "Successfully deleted 3 feedback records", resp.Message)
	})

	t.Run("optional tenant_id query parameter is passed to service", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByUserFunc: func(_ context.Context, filters *models.DeleteFeedbackRecordsByUserFilters) (int, error) {
				assert.Equal(t, "user-456", filters.UserID)
				require.NotNil(t, filters.TenantID)
				assert.Equal(t, "tenant-a", *filters.TenantID)

				return 1, nil
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodDelete, "http://test/v1/feedback-records?user_id=user-456&tenant_id=tenant-a", http.NoBody)
		rec := httptest.NewRecorder()

		handler.DeleteByUser(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("empty tenant_id returns bad request", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodDelete, "http://test/v1/feedback-records?user_id=user-123&tenant_id=", http.NoBody)
		rec := httptest.NewRecorder()

		handler.DeleteByUser(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("overlength tenant_id returns bad request", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)
		tenantID := strings.Repeat("a", 256)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodDelete, "http://test/v1/feedback-records?user_id=user-123&tenant_id="+tenantID, http.NoBody)
		rec := httptest.NewRecorder()

		handler.DeleteByUser(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("missing user_id returns bad request", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(), http.MethodDelete, "http://test/v1/feedback-records", http.NoBody)
		rec := httptest.NewRecorder()

		handler.DeleteByUser(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("empty user_id returns bad request", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodDelete, "http://test/v1/feedback-records?user_id=", http.NoBody)
		rec := httptest.NewRecorder()

		handler.DeleteByUser(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("overlength user_id returns bad request", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)
		userID := strings.Repeat("a", 256)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodDelete, "http://test/v1/feedback-records?user_id="+userID, http.NoBody)
		rec := httptest.NewRecorder()

		handler.DeleteByUser(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("service error returns 500", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByUserFunc: func(_ context.Context, _ *models.DeleteFeedbackRecordsByUserFilters) (int, error) {
				return 0, assert.AnError
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodDelete, "http://test/v1/feedback-records?user_id=user-789", http.NoBody)
		rec := httptest.NewRecorder()

		handler.DeleteByUser(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})

	t.Run("zero deleted returns 200 with deleted_count 0", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByUserFunc: func(_ context.Context, _ *models.DeleteFeedbackRecordsByUserFilters) (int, error) {
				return 0, nil
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodDelete, "http://test/v1/feedback-records?user_id=nonexistent", http.NoBody)
		rec := httptest.NewRecorder()

		handler.DeleteByUser(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var resp models.DeleteFeedbackRecordsByUserResponse

		err := json.Unmarshal(rec.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.Equal(t, int64(0), resp.DeletedCount)
		assert.Equal(t, "Successfully deleted 0 feedback records", resp.Message)
	})
}

func TestFeedbackRecordsHandler_DeleteBatch(t *testing.T) {
	idA := uuid.Must(uuid.NewV7())
	idB := uuid.Must(uuid.NewV7())
	idC := uuid.Must(uuid.NewV7())

	deleteBatchRequest := func(body string) *http.Request {
		return httptest.NewRequestWithContext(
			context.Background(), http.MethodPost, "http://test/v1/feedback-records/batch-delete", strings.NewReader(body))
	}

	t.Run("success returns deleted and not deleted IDs in request order", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByIDsFunc: func(_ context.Context, tenantID string, ids []uuid.UUID) ([]uuid.UUID, error) {
				assert.Equal(t, "org-123", tenantID)
				assert.Equal(t, []uuid.UUID{idA, idB, idC}, ids)

				// Return the deleted IDs out of order to prove the handler echoes request order.
				return []uuid.UUID{idC, idA}, nil
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		body, err := json.Marshal(map[string]any{
			"tenant_id": "org-123",
			"ids":       []string{idA.String(), idB.String(), idC.String()},
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")

		var resp models.BatchDeleteFeedbackRecordsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, int64(2), resp.DeletedCount)
		assert.Equal(t, []uuid.UUID{idA, idC}, resp.DeletedIDs)
		assert.Equal(t, []uuid.UUID{idB}, resp.NotDeletedIDs)
		assert.Equal(t, "Successfully deleted 2 feedback records", resp.Message)
	})

	t.Run("zero deleted returns 200 with empty arrays, not null", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByIDsFunc: func(context.Context, string, []uuid.UUID) ([]uuid.UUID, error) {
				return []uuid.UUID{}, nil
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		body, err := json.Marshal(map[string]any{
			"tenant_id": "org-123",
			"ids":       []string{idA.String()},
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `{
			"deleted_count": 0,
			"deleted_ids": [],
			"not_deleted_ids": ["`+idA.String()+`"],
			"message": "Successfully deleted 0 feedback records"
		}`, rec.Body.String())
	})

	t.Run("missing tenant_id returns validation problem", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		body, err := json.Marshal(map[string]any{"ids": []string{idA.String()}})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Equal(t, response.CodeValidation, problem.Code)
		assert.Contains(t, problem.InvalidParams, response.InvalidParam{Name: "tenant_id", Reason: "is required"})
	})

	t.Run("missing ids returns validation problem", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(`{"tenant_id":"org-123"}`))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Contains(t, problem.InvalidParams, response.InvalidParam{Name: "ids", Reason: "must be at least 1"})
	})

	t.Run("empty ids returns validation problem", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(`{"tenant_id":"org-123","ids":[]}`))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Contains(t, problem.InvalidParams, response.InvalidParam{Name: "ids", Reason: "must be at least 1"})
	})

	t.Run("duplicate ids returns validation problem", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		body, err := json.Marshal(map[string]any{
			"tenant_id": "org-123",
			"ids":       []string{idA.String(), idA.String()},
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Contains(t, problem.InvalidParams, response.InvalidParam{
			Name: "ids", Reason: "must not contain duplicate values",
		})
	})

	t.Run("more than 100 ids returns validation problem", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		ids := make([]string, 0, 101)
		for range 101 {
			ids = append(ids, uuid.NewString())
		}

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "ids": ids})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Contains(t, problem.InvalidParams, response.InvalidParam{Name: "ids", Reason: "must be at most 100"})
	})

	t.Run("exactly 100 ids is accepted", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByIDsFunc: func(context.Context, string, []uuid.UUID) ([]uuid.UUID, error) {
				return []uuid.UUID{}, nil
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		ids := make([]string, 0, 100)
		for range 100 {
			ids = append(ids, uuid.NewString())
		}

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "ids": ids})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		require.Equal(t, http.StatusOK, rec.Code)

		var resp models.BatchDeleteFeedbackRecordsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, int64(0), resp.DeletedCount)
		assert.Len(t, resp.NotDeletedIDs, 100)
	})

	t.Run("null id returns validation problem", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(`{"tenant_id":"org-123","ids":[null]}`))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Contains(t, problem.InvalidParams, response.InvalidParam{Name: "ids[0]", Reason: "is required"})
	})

	t.Run("all-zero UUID returns validation problem", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "ids": []string{uuid.Nil.String()}})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Contains(t, problem.InvalidParams, response.InvalidParam{Name: "ids[0]", Reason: "is required"})
	})

	t.Run("invalid tenant_id characters return validation problem", func(t *testing.T) {
		cases := []struct {
			name         string
			tenantID     string
			wantReasonIn string
		}{
			{name: "NUL byte", tenantID: "org-a\x00b", wantReasonIn: "NULL bytes"},
			{name: "U+FFFD", tenantID: "org-a\uFFFDb", wantReasonIn: "U+FFFD"},
		}

		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

				body, err := json.Marshal(map[string]any{
					"tenant_id": testCase.tenantID,
					"ids":       []string{idA.String()},
				})
				require.NoError(t, err)

				rec := httptest.NewRecorder()
				handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

				assert.Equal(t, http.StatusBadRequest, rec.Code)

				var problem response.ProblemDetails
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
				require.Len(t, problem.InvalidParams, 1)
				assert.Equal(t, "tenant_id", problem.InvalidParams[0].Name)
				assert.Contains(t, problem.InvalidParams[0].Reason, testCase.wantReasonIn)
			})
		}
	})

	t.Run("invalid UUID returns validation problem naming the element", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "ids": []string{"not-a-uuid"}})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Equal(t, response.CodeValidation, problem.Code)
		require.Len(t, problem.InvalidParams, 1)
		assert.Equal(t, "ids[0]", problem.InvalidParams[0].Name)
	})

	t.Run("unknown field returns validation problem", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		body, err := json.Marshal(map[string]any{
			"tenant_id": "org-123",
			"ids":       []string{idA.String()},
			"extra":     true,
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Contains(t, problem.InvalidParams, response.InvalidParam{
			Name: "extra", Reason: response.ReasonJSONMemberUnknown,
		})
	})

	t.Run("oversized body returns 413", func(t *testing.T) {
		handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})

		body := `{"tenant_id":"org-123","ids":["` + idA.String() + `"],"pad":"` + strings.Repeat("a", maxSmallJSONBodyBytes) + `"}`
		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(body))

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	t.Run("service validation error returns 400", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByIDsFunc: func(context.Context, string, []uuid.UUID) ([]uuid.UUID, error) {
				return nil, huberrors.NewValidationError("tenant_id", "tenant_id is required and cannot be empty")
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		body, err := json.Marshal(map[string]any{
			"tenant_id": "   ",
			"ids":       []string{idA.String()},
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Type"), "application/problem+json")
	})

	t.Run("tenant write conflict returns 409 with retryable code", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByIDsFunc: func(context.Context, string, []uuid.UUID) ([]uuid.UUID, error) {
				return nil, huberrors.NewTenantWriteConflictError("tenant data purge in progress for this tenant; retry later")
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		body, err := json.Marshal(map[string]any{
			"tenant_id": "org-123",
			"ids":       []string{idA.String()},
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		assert.Equal(t, http.StatusConflict, rec.Code)

		var problem response.ProblemDetails
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
		assert.Equal(t, response.CodeTenantWriteConflict, problem.Code)
		assert.Equal(t, response.ProblemTypeTenantWriteConflict, problem.Type)
	})

	t.Run("service error returns 500", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			deleteByIDsFunc: func(context.Context, string, []uuid.UUID) ([]uuid.UUID, error) {
				return nil, assert.AnError
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		body, err := json.Marshal(map[string]any{
			"tenant_id": "org-123",
			"ids":       []string{idA.String()},
		})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.DeleteBatch(rec, deleteBatchRequest(string(body)))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

// TestFeedbackRecordsHandler_BodyBounds locks the ingest cost bounds: an oversized body is
// rejected with 413 before being read into memory, and an over-long value_text with 400 — both
// before any service call, since every accepted value_text byte is later re-sent to the LLM and
// embedding providers by up to four enrichment pipelines.
func TestFeedbackRecordsHandler_BodyBounds(t *testing.T) {
	t.Run("oversized body returns 413", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		huge := strings.Repeat("a", maxFeedbackRecordBodyBytes+1024)
		body := []byte(`{"source_type":"survey","field_id":"q1","field_type":"text",` +
			`"tenant_id":"t","submission_id":"s","value_text":"` + huge + `"}`)

		req := httptest.NewRequestWithContext(
			context.Background(), http.MethodPost, "http://test/v1/feedback-records", bytes.NewReader(body))
		rec := httptest.NewRecorder()

		handler.Create(rec, req)

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	t.Run("over-long value_text returns 400", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		tooLong := strings.Repeat("a", 30001)
		body := []byte(`{"source_type":"survey","field_id":"q1","field_type":"text",` +
			`"tenant_id":"t","submission_id":"s","value_text":"` + tooLong + `"}`)

		req := httptest.NewRequestWithContext(
			context.Background(), http.MethodPost, "http://test/v1/feedback-records", bytes.NewReader(body))
		rec := httptest.NewRecorder()

		handler.Create(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("value_text at the cap is accepted", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			createFunc: func(_ context.Context, req *models.CreateFeedbackRecordRequest) (*models.FeedbackRecord, error) {
				return &models.FeedbackRecord{TenantID: req.TenantID}, nil
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		atCap := strings.Repeat("a", 30000)
		body := []byte(`{"source_type":"survey","field_id":"q1","field_type":"text",` +
			`"tenant_id":"t","submission_id":"s","value_text":"` + atCap + `"}`)

		req := httptest.NewRequestWithContext(
			context.Background(), http.MethodPost, "http://test/v1/feedback-records", bytes.NewReader(body))
		rec := httptest.NewRecorder()

		handler.Create(rec, req)

		assert.Equal(t, http.StatusCreated, rec.Code)
	})

	t.Run("over-long optional string fields return 400", func(t *testing.T) {
		base := `"source_type":"survey","field_id":"q1","field_type":"text","tenant_id":"t","submission_id":"s"`
		over256 := strings.Repeat("a", 256)
		over2049 := strings.Repeat("a", 2049)

		cases := map[string]string{
			"source_id":         `"source_id":"` + over256 + `"`,
			"source_name":       `"source_name":"` + over256 + `"`,
			"user_id":           `"user_id":"` + over256 + `"`,
			"value_id":          `"value_id":"` + over256 + `"`,
			"field_label":       `"field_label":"` + over2049 + `"`,
			"field_group_label": `"field_group_label":"` + over2049 + `"`,
		}

		for field, fragment := range cases {
			t.Run(field, func(t *testing.T) {
				handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})
				body := []byte("{" + base + "," + fragment + "}")

				req := httptest.NewRequestWithContext(
					context.Background(), http.MethodPost, "http://test/v1/feedback-records", bytes.NewReader(body))
				rec := httptest.NewRecorder()

				handler.Create(rec, req)

				assert.Equal(t, http.StatusBadRequest, rec.Code, "%s over its cap must be rejected", field)
			})
		}
	})

	t.Run("update body is bounded too", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		huge := strings.Repeat("a", maxFeedbackRecordBodyBytes+1024)
		req := httptest.NewRequestWithContext(
			context.Background(), http.MethodPatch,
			"http://test/v1/feedback-records/"+uuid.Must(uuid.NewV7()).String(),
			bytes.NewReader([]byte(`{"value_text":"`+huge+`"}`)))
		req.SetPathValue("id", uuid.Must(uuid.NewV7()).String())

		rec := httptest.NewRecorder()

		handler.Update(rec, req)

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})
}

func TestFeedbackRecordsHandler_Count(t *testing.T) {
	t.Run("success returns count", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			countFunc: func(_ context.Context, filters *models.ListFeedbackRecordsFilters) (int, error) {
				assert.Equal(t, "org-123", *filters.TenantID)

				return 42, nil
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodGet, "http://test/v1/feedback-records/count?tenant_id=org-123", http.NoBody)
		rec := httptest.NewRecorder()

		handler.Count(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var resp models.CountFeedbackRecordsResponse

		err := json.Unmarshal(rec.Body.Bytes(), &resp)
		require.NoError(t, err)
		assert.Equal(t, int64(42), resp.Count)
	})

	t.Run("missing tenant_id returns 400", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://test/v1/feedback-records/count", http.NoBody)
		rec := httptest.NewRecorder()

		handler.Count(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("service error returns 500", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			countFunc: func(_ context.Context, _ *models.ListFeedbackRecordsFilters) (int, error) {
				return 0, assert.AnError
			},
		}
		handler := NewFeedbackRecordsHandler(mock)

		req := httptest.NewRequestWithContext(context.Background(),
			http.MethodGet, "http://test/v1/feedback-records/count?tenant_id=org-123", http.NoBody)
		rec := httptest.NewRecorder()

		handler.Count(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

// value_number is documented in openapi.yaml as bounded to ±1e15 (below 2^53, so every integer
// in range round-trips through float64 exactly). Create and update must both enforce it.
func TestFeedbackRecordsHandler_ValueNumberBounds(t *testing.T) {
	cases := []struct {
		name   string
		value  string
		reject bool
	}{
		{name: "above max", value: "1000000000000001", reject: true},
		{name: "below min", value: "-1000000000000001", reject: true},
		{name: "far above max", value: "1e300", reject: true},
		{name: "at max", value: "1000000000000000"},
		{name: "at min", value: "-1000000000000000"},
		{name: "zero", value: "0"},
		{name: "fraction", value: "7.5"},
	}

	for _, bound := range cases {
		t.Run("create "+bound.name, func(t *testing.T) {
			mock := &mockFeedbackRecordsService{
				createFunc: func(_ context.Context, req *models.CreateFeedbackRecordRequest) (*models.FeedbackRecord, error) {
					return &models.FeedbackRecord{TenantID: req.TenantID, ValueNumber: req.ValueNumber}, nil
				},
			}
			handler := NewFeedbackRecordsHandler(mock)

			body := []byte(`{"source_type":"survey","field_id":"q1","field_type":"number",` +
				`"tenant_id":"t","submission_id":"s","value_number":` + bound.value + `}`)
			req := httptest.NewRequestWithContext(
				context.Background(), http.MethodPost, "http://test/v1/feedback-records", bytes.NewReader(body))
			rec := httptest.NewRecorder()

			handler.Create(rec, req)

			if bound.reject {
				assertRejectsValueNumber(t, rec)
			} else {
				assert.Equal(t, http.StatusCreated, rec.Code)
			}
		})

		t.Run("update "+bound.name, func(t *testing.T) {
			handler := NewFeedbackRecordsHandler(&mockFeedbackRecordsService{})
			id := uuid.Must(uuid.NewV7()).String()

			req := httptest.NewRequestWithContext(
				context.Background(), http.MethodPatch, "http://test/v1/feedback-records/"+id,
				bytes.NewReader([]byte(`{"value_number":`+bound.value+`}`)))
			req.SetPathValue("id", id)

			rec := httptest.NewRecorder()

			handler.Update(rec, req)

			if bound.reject {
				assertRejectsValueNumber(t, rec)
			} else {
				assert.Equal(t, http.StatusOK, rec.Code)
			}
		})
	}
}

func assertRejectsValueNumber(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()

	assert.Equal(t, http.StatusBadRequest, rec.Code)

	var problem response.ProblemDetails
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	require.Len(t, problem.InvalidParams, 1)
	assert.Equal(t, "value_number", problem.InvalidParams[0].Name)
}

func TestFeedbackRecordsHandler_BatchCreate(t *testing.T) {
	batchCreateRequest := func(body string) *http.Request {
		return httptest.NewRequestWithContext(
			context.Background(), http.MethodPost, "http://test/v1/feedback-records/batch-create", strings.NewReader(body))
	}

	record := func(field string) map[string]any {
		return map[string]any{
			"source_type": "survey", "field_id": field, "field_type": "text",
			"value_text": "hi", "submission_id": "sub-1",
		}
	}

	problemParams := func(t *testing.T, rec *httptest.ResponseRecorder) []string {
		t.Helper()

		var problem struct {
			InvalidParams []struct {
				Name string `json:"name"`
			} `json:"invalid_params"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))

		names := make([]string, len(problem.InvalidParams))
		for i, param := range problem.InvalidParams {
			names[i] = param.Name
		}

		return names
	}

	t.Run("success returns 200 with the service response", func(t *testing.T) {
		created := &models.FeedbackRecord{
			ID: uuid.Must(uuid.NewV7()), TenantID: "org-123", FieldID: "q1", FieldType: models.FieldTypeText,
		}
		mock := &mockFeedbackRecordsService{
			createBatchFunc: func(
				_ context.Context, tenantID string, items []models.BatchCreateFeedbackRecordItem,
			) (*models.BatchCreateFeedbackRecordsResponse, error) {
				assert.Equal(t, "org-123", tenantID)
				require.Len(t, items, 2)
				assert.Equal(t, "q1", items[0].FieldID)
				assert.Equal(t, "q2", items[1].FieldID)

				return &models.BatchCreateFeedbackRecordsResponse{
					Results: []models.BatchCreateFeedbackRecordResult{
						{Status: models.BatchCreateStatusCreated, Record: created},
						{Status: models.BatchCreateStatusDuplicate, Record: created},
					},
					CreatedCount: 1, DuplicateCount: 1,
				}, nil
			},
		}

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "records": []any{record("q1"), record("q2")}})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		NewFeedbackRecordsHandler(mock).BatchCreate(rec, batchCreateRequest(string(body)))

		require.Equal(t, http.StatusOK, rec.Code)

		var resp models.BatchCreateFeedbackRecordsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, 1, resp.CreatedCount)
		assert.Equal(t, 1, resp.DuplicateCount)
		assert.Equal(t, models.BatchCreateStatusDuplicate, resp.Results[1].Status)
	})

	t.Run("tenant_id on an item is rejected as unknown", func(t *testing.T) {
		item := record("q1")
		item["tenant_id"] = "other-tenant"

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "records": []any{item}})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		NewFeedbackRecordsHandler(&mockFeedbackRecordsService{}).BatchCreate(rec, batchCreateRequest(string(body)))

		require.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, []string{"records[0].tenant_id"}, problemParams(t, rec))
	})

	t.Run("a batch failing in more places than ErrorModel allows lists the first 100", func(t *testing.T) {
		// 26 empty records fail four required fields each: 104 failures against maxItems 100.
		empty := make([]any, 26)
		for i := range empty {
			empty[i] = map[string]any{}
		}

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "records": empty})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		NewFeedbackRecordsHandler(&mockFeedbackRecordsService{}).BatchCreate(rec, batchCreateRequest(string(body)))

		require.Equal(t, http.StatusBadRequest, rec.Code)

		params := problemParams(t, rec)
		assert.Len(t, params, response.MaxInvalidParams)
		assert.Equal(t, "records[0].source_type", params[0], "the first failures are kept, in order")
	})

	t.Run("an invalid item is named by its index", func(t *testing.T) {
		bad := record("q2")
		bad["value_number"] = 1e16

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "records": []any{record("q1"), bad}})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		NewFeedbackRecordsHandler(&mockFeedbackRecordsService{}).BatchCreate(rec, batchCreateRequest(string(body)))

		require.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, problemParams(t, rec), "records[1].value_number")
	})

	t.Run("an invalid field_type is named by its index", func(t *testing.T) {
		bad := record("q2")
		bad["field_type"] = "textt"

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "records": []any{record("q1"), bad}})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		NewFeedbackRecordsHandler(&mockFeedbackRecordsService{}).BatchCreate(rec, batchCreateRequest(string(body)))

		require.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, []string{"records[1].field_type"}, problemParams(t, rec))
	})

	t.Run("empty and oversized record lists are rejected", func(t *testing.T) {
		tooMany := make([]any, models.MaxBatchCreateFeedbackRecords+1)
		for i := range tooMany {
			tooMany[i] = record(fmt.Sprintf("q%d", i))
		}

		for _, records := range [][]any{{}, tooMany} {
			body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "records": records})
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			NewFeedbackRecordsHandler(&mockFeedbackRecordsService{}).BatchCreate(rec, batchCreateRequest(string(body)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, problemParams(t, rec), "records")
		}
	})

	t.Run("body over the batch limit returns 413", func(t *testing.T) {
		body := `{"tenant_id":"org-123","records":[{"value_text":"` + strings.Repeat("a", maxBatchCreateBodyBytes) + `"}]}`

		rec := httptest.NewRecorder()
		NewFeedbackRecordsHandler(&mockFeedbackRecordsService{}).BatchCreate(rec, batchCreateRequest(body))

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	t.Run("tenant write conflict returns 409 with Retry-After", func(t *testing.T) {
		mock := &mockFeedbackRecordsService{
			createBatchFunc: func(
				context.Context, string, []models.BatchCreateFeedbackRecordItem,
			) (*models.BatchCreateFeedbackRecordsResponse, error) {
				return nil, huberrors.NewTenantWriteConflictError("tenant purge in progress")
			},
		}

		body, err := json.Marshal(map[string]any{"tenant_id": "org-123", "records": []any{record("q1")}})
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		NewFeedbackRecordsHandler(mock).BatchCreate(rec, batchCreateRequest(string(body)))

		require.Equal(t, http.StatusConflict, rec.Code)
		assert.Equal(t, "5", rec.Header().Get("Retry-After"))
		assert.Contains(t, rec.Body.String(), `"tenant_write_conflict"`)
	})
}
