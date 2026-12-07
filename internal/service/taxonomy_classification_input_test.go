package service

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func replaceClassificationText(input *models.TaxonomyClassifyRequest, text string) {
	digest := sha256.Sum256([]byte(text))
	input.Records[0].Text = text
	input.Records[0].SourceHash = hex.EncodeToString(digest[:])
}

func classificationChain(depth int) []models.TaxonomyClassifyTopic {
	topics := make([]models.TaxonomyClassifyTopic, depth)
	for i := range topics {
		topics[i] = models.TaxonomyClassifyTopic{ID: uuid.New(), Label: "Topic"}
		if i > 0 {
			topics[i].ParentID = &topics[i-1].ID
		}
	}

	return topics
}

func TestTaxonomyClassificationInputLimits(t *testing.T) {
	cases := []struct {
		name     string
		at       func(*models.TaxonomyClassifyRequest)
		overflow func(*models.TaxonomyClassifyRequest)
	}{
		{"records", func(snapshot *models.TaxonomyClassifyRequest) {
			base := snapshot.Records[0]

			snapshot.Records = make([]models.TaxonomyClassifyRecord, models.TaxonomyClassifyRecordLimit)
			for i := range snapshot.Records {
				snapshot.Records[i] = base
				snapshot.Records[i].ID = uuid.New()
			}
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			record := snapshot.Records[0]
			record.ID = uuid.New()
			snapshot.Records = append(snapshot.Records, record)
		}},
		{"topics", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics = make([]models.TaxonomyClassifyTopic, models.TaxonomyClassifyTopicLimit)
			for i := range snapshot.Topics {
				snapshot.Topics[i] = models.TaxonomyClassifyTopic{ID: uuid.New(), Label: "Topic"}
			}
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics = append(snapshot.Topics, models.TaxonomyClassifyTopic{ID: uuid.New(), Label: "Extra"})
		}},
		{"aliases", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics[0].Aliases = make([]string, models.TaxonomyClassifyAliasLimit)
			for i := range snapshot.Topics[0].Aliases {
				snapshot.Topics[0].Aliases[i] = "Alias"
			}
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics[0].Aliases = append(snapshot.Topics[0].Aliases, "Extra")
		}},
		{"Unicode label", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics[0].Label = strings.Repeat("é", models.TaxonomyClassifyLabelCharacters)
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics[0].Label += "é"
		}},
		{"Unicode alias", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics[0].Aliases = []string{strings.Repeat("é", models.TaxonomyClassifyLabelCharacters)}
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics[0].Aliases[0] += "é"
		}},
		{"original UTF8 bytes", func(snapshot *models.TaxonomyClassifyRequest) {
			replaceClassificationText(snapshot, strings.Repeat("😀", models.TaxonomyClassifyTextBytes/4))
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			replaceClassificationText(snapshot, snapshot.Records[0].Text+"x")
		}},
		{"question code points", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Records[0].Question = strings.Repeat("é", models.TaxonomyClassifyQuestionChars)
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Records[0].Question += "é"
		}},
		{"translation code points", func(snapshot *models.TaxonomyClassifyRequest) {
			text := strings.Repeat("é", models.TaxonomyClassifyTextBytes)
			snapshot.Records[0].Translation = &text
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			*snapshot.Records[0].Translation += "é"
		}},
		{"context UTF8 bytes", func(snapshot *models.TaxonomyClassifyRequest) {
			id := "applied"
			snapshot.Context = models.TaxonomyClassifyContext{
				GraphID:  &id,
				Revision: 1,
				Document: strings.Repeat("😀",
					models.TaxonomyClassifyContextBytes/4),
			}
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Context.Document += "x"
		}},
		{"tenant code points", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.TenantID = strings.Repeat("é", 255)
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.TenantID += "é"
		}},
		{"job code points", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.JobID = strings.Repeat("é", 255)
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.JobID += "é"
		}},
		{"graph code points", func(snapshot *models.TaxonomyClassifyRequest) {
			id := strings.Repeat("é", 255)
			snapshot.Context.GraphID = &id
		}, func(snapshot *models.TaxonomyClassifyRequest) {
			*snapshot.Context.GraphID += "é"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := classifyClientInput()
			tc.at(&input)
			require.NoError(t, validateClassificationRequest(input))
			tc.overflow(&input)
			require.ErrorIs(t, validateClassificationRequest(input), ErrTaxonomyClassificationInputLimit)
		})
	}
}

func TestTaxonomyClassificationRejectsInvalidSnapshots(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*models.TaxonomyClassifyRequest)
	}{
		{"missing tree", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.TreeID = uuid.Nil
		}},
		{"invalid tree revision", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.TreeRevision = 0
		}},
		{"empty record batch", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Records = nil
		}},
		{"blank tenant", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.TenantID = " "
		}},
		{"blank job", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.JobID = " "
		}},
		{"duplicate record", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Records = append(snapshot.Records, snapshot.Records[0])
		}},
		{"missing original ID", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Records[0].ID = uuid.Nil
		}},
		{"blank original", func(snapshot *models.TaxonomyClassifyRequest) {
			replaceClassificationText(snapshot, " ")
		}},
		{"malformed original Unicode", func(snapshot *models.TaxonomyClassifyRequest) {
			replaceClassificationText(snapshot, string([]byte{0xff}))
		}},
		{"stale source hash", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Records[0].SourceHash = strings.Repeat("0", 64)
		}},
		{"duplicate topic", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics = append(snapshot.Topics, snapshot.Topics[0])
		}},
		{"missing topic ID", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics[0].ID = uuid.Nil
		}},
		{"blank topic", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics[0].Label = " "
		}},
		{"blank alias", func(snapshot *models.TaxonomyClassifyRequest) { snapshot.Topics[0].Aliases = []string{" "} }},
		{"foreign parent", func(snapshot *models.TaxonomyClassifyRequest) {
			id := uuid.New()
			snapshot.Topics[0].ParentID = &id
		}},
		{"cyclic tree", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Topics[0].ParentID = &snapshot.Topics[1].ID
			snapshot.Topics[1].ParentID = &snapshot.Topics[0].ID
		}},
		{"negative context revision", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Context.Revision = -1
		}},
		{"unattributed applied context", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Context.Revision = 1
		}},
		{"content on unavailable context", func(snapshot *models.TaxonomyClassifyRequest) {
			snapshot.Context.Document = "old content"
		}},
		{"blank graph identity", func(snapshot *models.TaxonomyClassifyRequest) {
			id := " "
			snapshot.Context.GraphID = &id
		}},
		{"malformed context Unicode", func(snapshot *models.TaxonomyClassifyRequest) {
			id := "graph"
			snapshot.Context = models.TaxonomyClassifyContext{GraphID: &id, Revision: 1, Document: string([]byte{0xff})}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := classifyClientInput()
			tc.mutate(&input)
			require.ErrorIs(t, validateClassificationRequest(input), ErrTaxonomyClassificationInvalidInput)
		})
	}

	input := classifyClientInput()
	input.Topics = classificationChain(models.TaxonomyClassifyDepthLimit)
	require.NoError(t, validateClassificationRequest(input))
	input.Topics = classificationChain(models.TaxonomyClassifyDepthLimit + 1)
	require.ErrorIs(t, validateClassificationRequest(input), ErrTaxonomyClassificationInvalidInput)
}

func TestTaxonomyClassificationWriterByteBoundary(t *testing.T) {
	var body classificationBuffer

	count, err := body.Write([]byte(strings.Repeat("x", models.TaxonomyClassifyBodyBytes)))
	require.NoError(t, err)
	require.Equal(t, models.TaxonomyClassifyBodyBytes, count)
	count, err = body.Write([]byte("x"))
	require.ErrorIs(t, err, ErrTaxonomyClassificationInputLimit)
	require.Zero(t, count)
	require.Len(t, body.Bytes(), models.TaxonomyClassifyBodyBytes)
}
