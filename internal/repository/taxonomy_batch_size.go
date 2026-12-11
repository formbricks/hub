package repository

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/formbricks/hub/internal/models"
)

// Match the compute client's encoding: escaping, rather than original byte length,
// determines whether a supported set of originals needs more than one dispatch.
func packTaxonomyBatch(request *models.TaxonomyClassifyRequest, exclusions []string, discovery bool) error {
	records := request.Records
	request.Records = []models.TaxonomyClassifyRecord{}

	var envelope any = request
	if discovery {
		envelope = models.TaxonomyDiscoverRequest{TaxonomyClassifyRequest: *request, ExcludedConcepts: exclusions}
	}

	raw, err := json.Marshal(envelope, jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false), jsontext.AllowInvalidUTF8(false))
	if err != nil {
		return fmt.Errorf("measure taxonomy batch envelope: %w", err)
	}

	bytes := len(raw)
	for _, record := range records {
		raw, err := json.Marshal(record, jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false), jsontext.AllowInvalidUTF8(false))
		if err != nil {
			return fmt.Errorf("measure taxonomy original: %w", err)
		}

		extra := len(raw)
		if len(request.Records) > 0 {
			extra++ // Comma between records in the existing empty array.
		}

		if bytes+extra > models.TaxonomyClassifyBodyBytes && len(request.Records) > 0 {
			break
		}

		request.Records = append(request.Records, record)
		bytes += extra
		// Keep an individually oversized original for the existing explicit unsupported
		// outcome, without charging attempts to the other deferred originals.
		if bytes > models.TaxonomyClassifyBodyBytes {
			break
		}
	}

	return nil
}
