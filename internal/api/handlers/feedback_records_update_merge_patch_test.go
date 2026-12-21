package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/api/response"
	"github.com/formbricks/hub/internal/models"
)

// TestUpdateFeedbackRecord_MergePatchMembers pins, from the HTTP body to the service call, the three
// RFC 7396 states of the clearable update members (ENG-8151): an omitted member reaches the service
// as absent (leave unchanged), an explicit null as present with no value (clear to SQL NULL), and a
// value as present with that value. Before the fix the first two were indistinguishable.
func TestUpdateFeedbackRecord_MergePatchMembers(t *testing.T) {
	t.Parallel()

	date := time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)

	cases := []struct {
		name  string
		body  string
		check func(t *testing.T, req *models.UpdateFeedbackRecordRequest)
	}{
		{
			name: "omitted members are absent",
			body: `{"value_text":"only text"}`,
			check: func(t *testing.T, req *models.UpdateFeedbackRecordRequest) {
				t.Helper()
				assert.False(t, req.ValueID.Present, "value_id")
				assert.False(t, req.ValueNumber.Present, "value_number")
				assert.False(t, req.ValueBoolean.Present, "value_boolean")
				assert.False(t, req.ValueDate.Present, "value_date")
				assert.False(t, req.UserID.Present, "user_id")
			},
		},
		{
			name: "explicit nulls are present with no value",
			body: `{"value_id":null,"value_number":null,"value_boolean":null,"value_date":null,"user_id":null}`,
			check: func(t *testing.T, req *models.UpdateFeedbackRecordRequest) {
				t.Helper()
				assert.Equal(t, models.OptionalNull[string](), req.ValueID, "value_id")
				assert.Equal(t, models.OptionalNull[float64](), req.ValueNumber, "value_number")
				assert.Equal(t, models.OptionalNull[bool](), req.ValueBoolean, "value_boolean")
				assert.Equal(t, models.OptionalNull[time.Time](), req.ValueDate, "value_date")
				assert.Equal(t, models.OptionalNull[string](), req.UserID, "user_id")
			},
		},
		{
			name: "values are present with the value",
			body: `{"value_id":"opt_a","value_number":4.5,"value_boolean":false,` +
				`"value_date":"2026-05-04T03:02:01Z","user_id":"user-1"}`,
			check: func(t *testing.T, req *models.UpdateFeedbackRecordRequest) {
				t.Helper()
				assert.Equal(t, models.OptionalOf("opt_a"), req.ValueID, "value_id")
				assert.Equal(t, models.OptionalOf(4.5), req.ValueNumber, "value_number")
				assert.Equal(t, models.OptionalOf(false), req.ValueBoolean, "value_boolean")
				require.True(t, req.ValueDate.Present && req.ValueDate.Value != nil, "value_date")
				assert.True(t, req.ValueDate.Value.Equal(date), "value_date = %v", req.ValueDate.Value)
				assert.Equal(t, models.OptionalOf("user-1"), req.UserID, "user_id")
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var got *models.UpdateFeedbackRecordRequest

			mock := &mockFeedbackRecordsService{
				updateFunc: func(_ context.Context, id uuid.UUID, req *models.UpdateFeedbackRecordRequest) (*models.FeedbackRecord, error) {
					got = req

					return &models.FeedbackRecord{ID: id}, nil
				},
			}

			rec := serveUpdate(t, mock, testCase.body)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.NotNil(t, got, "service was not called")
			testCase.check(t, got)
		})
	}
}

// TestUpdateFeedbackRecord_RejectsInvalidMergePatchValues pins the validation that still applies to
// a present value: "" is not an id (send null to clear, ENG-8151), and the existing bounds and
// null-byte rules carry over from the *T fields. None of these may reach the service.
func TestUpdateFeedbackRecord_RejectsInvalidMergePatchValues(t *testing.T) {
	t.Parallel()

	cases := []struct {
		body   string
		member string
	}{
		{`{"value_id":""}`, "value_id"},
		{`{"user_id":""}`, "user_id"},
		{`{"value_id":"` + strings.Repeat("a", 256) + `"}`, "value_id"},
		{`{"user_id":"a\u0000b"}`, "user_id"},
		{`{"value_number":1e16}`, "value_number"},
	}

	for _, testCase := range cases {
		t.Run(testCase.member+" "+testCase.body[:min(len(testCase.body), 40)], func(t *testing.T) {
			t.Parallel()

			mock := &mockFeedbackRecordsService{
				updateFunc: func(context.Context, uuid.UUID, *models.UpdateFeedbackRecordRequest) (*models.FeedbackRecord, error) {
					t.Error("service must not be called for an invalid body")

					return nil, nil
				},
			}

			rec := serveUpdate(t, mock, testCase.body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

			var problem response.ProblemDetails
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
			require.Len(t, problem.InvalidParams, 1, rec.Body.String())
			assert.Equal(t, testCase.member, problem.InvalidParams[0].Name)
		})
	}
}

// TestCreateFeedbackRecord_RejectsEmptyIDs pins that create applies the same rule as update: "" is
// not a value_id or user_id (omit the member or send null instead).
func TestCreateFeedbackRecord_RejectsEmptyIDs(t *testing.T) {
	t.Parallel()

	for _, member := range []string{"value_id", "user_id"} {
		t.Run(member, func(t *testing.T) {
			t.Parallel()

			mock := &mockFeedbackRecordsService{
				createFunc: func(context.Context, *models.CreateFeedbackRecordRequest) (*models.FeedbackRecord, error) {
					t.Error("service must not be called for an invalid body")

					return nil, nil
				},
			}

			body := `{"source_type":"survey","field_id":"q1","field_type":"categorical",` +
				`"tenant_id":"tenant-1","submission_id":"submission-1","` + member + `":""}`
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost,
				"http://test/v1/feedback-records", strings.NewReader(body))
			rec := httptest.NewRecorder()

			NewFeedbackRecordsHandler(mock).Create(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

			var problem response.ProblemDetails
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
			require.Len(t, problem.InvalidParams, 1, rec.Body.String())
			assert.Equal(t, member, problem.InvalidParams[0].Name)
			assert.Contains(t, problem.InvalidParams[0].Reason, "must not be empty")
		})
	}
}

func serveUpdate(t *testing.T, service *mockFeedbackRecordsService, body string) *httptest.ResponseRecorder {
	t.Helper()

	id := uuid.New()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPatch,
		"http://test/v1/feedback-records/"+id.String(), strings.NewReader(body))
	req.SetPathValue("id", id.String())

	rec := httptest.NewRecorder()
	NewFeedbackRecordsHandler(service).Update(rec, req)

	return rec
}
