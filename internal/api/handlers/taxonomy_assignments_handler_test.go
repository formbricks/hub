package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTopicAssignmentReadWithoutServiceReturnsUnavailable(t *testing.T) {
	t.Parallel()

	const recordID = "01890f0e-7c6b-7c90-8e01-0f1e2d3c4b5a"

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/v1/feedback-records/"+recordID+"/taxonomy/assignments?tenant_id=assignment-test", nil)
	req.SetPathValue("id", recordID)

	rec := httptest.NewRecorder()

	NewTaxonomyHandler(TaxonomyHandlerDependencies{}).GetFeedbackRecordTopicAssignments(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("assignment read without service: status %d, want 503", rec.Code)
	}
}
