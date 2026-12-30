package repository

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

func vocabularyTopics(count int) []models.TaxonomyClassifyTopic {
	topics := make([]models.TaxonomyClassifyTopic, 0, count)
	for range count {
		topics = append(topics, models.TaxonomyClassifyTopic{ID: uuid.New(), Label: "Topic", Aliases: []string{}})
	}

	return topics
}

func TestCuratedVocabularyFits(t *testing.T) {
	t.Parallel()

	addition := vocabularyTopics(1)
	oversized := strings.Repeat("x", taxonomyVocabularyByteLimit)

	cases := map[string]struct {
		live       []models.TaxonomyClassifyTopic
		exclusions []string
		additions  []models.TaxonomyClassifyTopic
		want       bool
	}{
		"room for the additions":      {vocabularyTopics(3), []string{"Old"}, addition, true},
		"at the topic limit":          {vocabularyTopics(models.MaxCuratedTaxonomyTopics - 1), nil, addition, true},
		"one past the topic limit":    {vocabularyTopics(models.MaxCuratedTaxonomyTopics), nil, addition, false},
		"exclusions fill the bytes":   {vocabularyTopics(1), []string{oversized}, addition, false},
		"live labels fill the bytes":  {[]models.TaxonomyClassifyTopic{{ID: uuid.New(), Label: oversized}}, nil, nil, false},
		"additions alone overflow it": {nil, nil, []models.TaxonomyClassifyTopic{{ID: uuid.New(), Label: oversized}}, false},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := curatedVocabularyFits(testCase.live, testCase.exclusions, testCase.additions)
			if err != nil {
				t.Fatalf("curatedVocabularyFits: %v", err)
			}

			if got != testCase.want {
				t.Fatalf("curatedVocabularyFits = %v, want %v", got, testCase.want)
			}
		})
	}
}
