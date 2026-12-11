package tests

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyBatchPreservesCanonicalContextAtAcceptedByteBoundary(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "compact-context-boundary", 3)
	document := models.KnowledgeGraphContextDocument{SchemaVersion: 1, Sections: []models.KnowledgeGraphContextSection{}}

	description := strings.Repeat("x", 4000)
	for section := range 4 {
		current := models.KnowledgeGraphContextSection{
			ID:          fmt.Sprintf("section-%d", section),
			Name:        "Section",
			Description: &description,
			Items:       []models.KnowledgeGraphContextItem{},
		}
		for item := range 14 {
			current.Items = append(current.Items, models.KnowledgeGraphContextItem{
				ID:          fmt.Sprintf("item-%d-%d", section, item),
				Name:        "Item",
				Description: &description,
			})
		}

		document.Sections = append(document.Sections, current)
	}

	raw, _, err := document.CanonicalContent()
	require.NoError(t, err)
	// Keep each field valid while filling the remaining budget with additional items.
	for len(raw) < models.TaxonomyContextMaxDocumentBytes-100 {
		available := min(models.TaxonomyContextMaxDocumentBytes-len(raw)-100, 4000)

		value := strings.Repeat("x", available)
		document.Sections[0].Items = append(document.Sections[0].Items, models.KnowledgeGraphContextItem{
			ID:          fmt.Sprintf("extra-%d", len(document.Sections[0].Items)),
			Name:        "Extra",
			Description: &value,
		})
		raw, _, err = document.CanonicalContent()
		require.NoError(t, err)
	}

	require.LessOrEqual(t, len(raw), models.TaxonomyContextMaxDocumentBytes)
	applied, err := fixture.harness.repo.ApplyContext(t.Context(), models.ApplyTaxonomyContextRequest{
		TenantID:              fixture.tenant,
		ConfigurationRevision: 1,
		GraphID:               "graph",
		GraphRevision:         1,
		Document:              document,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, applied.GraphRevision)
	fixture.job, err = fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID:         fixture.tenant,
		ActorID:          "manager",
		ExpectedRevision: 1,
		MutationID:       uuid.New(),
		TreeID:           fixture.tree.rootID,
	})
	require.NoError(t, err)
	batch, err := fixture.jobs.ClaimDiscoveryBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.LessOrEqual(t, len(batch.Request.Context.Document), models.TaxonomyClassifyContextBytes,
		"accepted context must fit the dispatch contract")

	var actual models.KnowledgeGraphContextDocument
	require.NoError(t, json.Unmarshal([]byte(batch.Request.Context.Document), &actual))
	require.Equal(t, document, actual, "the full applied context must be preserved")
}
