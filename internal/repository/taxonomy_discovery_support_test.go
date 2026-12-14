package repository

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestDiscoveryHierarchyWithholdsDescendantsOfErasedParent(t *testing.T) {
	existing, erasedParent, child, grandchild := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	newRoot, newChild, existingChild := uuid.New(), uuid.New(), uuid.New()
	// Descendants precede their proposed parents: reconciliation must not depend on provider order.
	candidates := []models.TaxonomyDiscoveryCandidate{
		{ID: grandchild, ParentID: &child},
		{ID: newChild, ParentID: &newRoot},
		{ID: child, ParentID: &erasedParent},
		{ID: newRoot},
		{ID: existingChild, ParentID: &existing},
	}
	retained := retainSupportedDiscoveryHierarchy([]models.TaxonomyClassifyTopic{{ID: existing}}, candidates)

	ids := make([]uuid.UUID, 0, len(retained))
	for _, candidate := range retained {
		ids = append(ids, candidate.ID)
	}

	require.ElementsMatch(t, []uuid.UUID{newRoot, newChild, existingChild}, ids)
}
