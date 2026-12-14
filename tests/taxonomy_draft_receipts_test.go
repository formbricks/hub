package tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestStartOverReceiptLimitsKeepExistingRetriesAndDiscardAvailable(t *testing.T) {
	for _, operation := range []string{"create", "apply"} {
		t.Run(operation, func(t *testing.T) {
			fixture := newReadyStartOverFixture(t, "draft-receipt-limit-"+operation)

			count := 10000
			if operation == "create" {
				count--
			}

			_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_draft_requests
    (tenant_id,mutation_id,draft_id,actor_id,operation,request_hash)
    SELECT $1,gen_random_uuid(),$2,'fixture-owner',$3,repeat('a',64) FROM generate_series(1,$4)`,
				fixture.tenant, fixture.draft.ID, operation, count)
			require.NoError(t, err)

			endpoint := fixture.harness.server.URL + "/v1/taxonomy/drafts"

			var retried models.TaxonomyDraft
			requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, fixture.harness.apiKey,
				fixture.input.Request, http.StatusAccepted, &retried)
			require.Equal(t, fixture.draft.ID, retried.ID)

			if operation == "create" {
				input := fixture.input.Request
				input.MutationID = uuid.New()
				requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, fixture.harness.apiKey, input, http.StatusConflict, nil)
			} else {
				action := models.TaxonomyDraftActionRequest{TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New()}
				requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint+"/"+fixture.draft.ID.String()+"/apply",
					fixture.harness.apiKey, action, http.StatusConflict, nil)
			}

			action := models.TaxonomyDraftActionRequest{TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New()}

			var discarded models.TaxonomyDraft
			requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint+"/"+fixture.draft.ID.String()+"/discard",
				fixture.harness.apiKey, action, http.StatusOK, &discarded)
			require.Equal(t, "discarded", discarded.State)
		})
	}
}
