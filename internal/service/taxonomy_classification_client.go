package service

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/observability"
)

const taxonomyClassificationTimeout = 150 * time.Second

var (
	// ErrTaxonomyClassificationInvalidInput rejects a malformed original snapshot.
	ErrTaxonomyClassificationInvalidInput = errors.New("invalid taxonomy classification snapshot")
	// ErrTaxonomyClassificationInputLimit bounds compute transport without trimming stored vocabulary.
	ErrTaxonomyClassificationInputLimit = errors.New("taxonomy classification input exceeds processing limits")
	// ErrTaxonomyClassificationUnavailable identifies an unavailable compute connection.
	ErrTaxonomyClassificationUnavailable = errors.New("taxonomy classification service unavailable")
	// ErrTaxonomyClassificationInvalidResponse rejects untrusted results without echoing their content.
	ErrTaxonomyClassificationInvalidResponse = errors.New("invalid taxonomy classification response")
	// ErrTaxonomyClassificationResponseLimit bounds response parsing.
	ErrTaxonomyClassificationResponseLimit = errors.New("taxonomy classification response exceeds processing limits")
)

type classificationBuffer struct{ value bytes.Buffer }

func (b *classificationBuffer) Write(value []byte) (int, error) {
	if len(value) > models.TaxonomyClassifyBodyBytes-b.value.Len() {
		return 0, ErrTaxonomyClassificationInputLimit
	}

	count, _ := b.value.Write(value) // bytes.Buffer writes cannot return an error.

	return count, nil
}

func (b *classificationBuffer) Bytes() []byte { return b.value.Bytes() }

// ClassifyAnswers calls bounded compute only. The job repository still owns source guards and publication.
func (c *TaxonomyClient) ClassifyAnswers(ctx context.Context,
	input models.TaxonomyClassifyRequest) (*models.TaxonomyClassifyResponse,
	error,
) {
	if err := ctx.Err(); err != nil {
		return nil, classificationTransportError(err)
	}

	if err := validateClassificationRequest(input); err != nil {
		return nil, err
	}

	var body classificationBuffer
	if err := json.MarshalWrite(&body,
		input,
		jsontext.EscapeForHTML(false),
		jsontext.EscapeForJS(false),
		jsontext.AllowInvalidUTF8(false)); err != nil {
		if errors.Is(err, ErrTaxonomyClassificationInputLimit) {
			return nil, ErrTaxonomyClassificationInputLimit
		}

		return nil, ErrTaxonomyClassificationInvalidInput
	}

	endpoint, err := url.JoinPath(c.baseURL, "/v1/classify")
	if err != nil {
		return nil, ErrTaxonomyClassificationUnavailable
	}

	ctx, cancel := context.WithTimeout(ctx, taxonomyClassificationTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body.Bytes()))
	if err != nil {
		return nil, ErrTaxonomyClassificationUnavailable
	}

	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	if requestID := observability.RequestIDFromContext(ctx); requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
	}

	resp, err := c.classificationHTTPClient.Do(req)
	if err != nil {
		return nil, classificationTransportError(err)
	}

	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrTaxonomyServiceUnexpectedStatus, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, models.TaxonomyClassifyBodyBytes+1))
	if err != nil {
		return nil, classificationTransportError(err)
	}

	if len(raw) > models.TaxonomyClassifyBodyBytes {
		return nil, ErrTaxonomyClassificationResponseLimit
	}

	return readClassificationResponse(raw, input)
}

func classificationTransportError(err error) error {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return errors.Join(ErrTaxonomyClassificationUnavailable, cause)
		}
	}

	return ErrTaxonomyClassificationUnavailable
}
