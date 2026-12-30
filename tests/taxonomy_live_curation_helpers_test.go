package tests

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

// applyNewTaxonomyConfiguration applies a configuration revision. Live-tree work cannot rebase onto
// a configuration change, so it obsoletes running and paused snapshots.
func applyNewTaxonomyConfiguration(t *testing.T, fixture classificationJobFixture, revision int64) {
	t.Helper()

	_, err := fixture.harness.repo.ApplyContext(t.Context(), models.ApplyTaxonomyContextRequest{
		TenantID: fixture.tenant, ConfigurationRevision: revision, GraphID: "changed-configuration", GraphRevision: revision,
		Document: models.KnowledgeGraphContextDocument{SchemaVersion: 1, Sections: []models.KnowledgeGraphContextSection{}},
	})
	require.NoError(t, err)
}

func topicLabels(topics []models.TaxonomyClassifyTopic) []string {
	labels := make([]string, 0, len(topics))
	for _, topic := range topics {
		labels = append(labels, topic.Label)
	}

	return labels
}

func reasonOf(job *models.TaxonomyJob) string {
	if job.Reason == nil {
		return ""
	}

	return *job.Reason
}
