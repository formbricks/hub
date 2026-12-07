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

const taxonomyComputeTimeout = 150 * time.Second

var (
	// ErrTaxonomyComputeInvalidInput rejects a malformed original snapshot.
	ErrTaxonomyComputeInvalidInput = errors.New("invalid taxonomy compute snapshot")
	// ErrTaxonomyComputeInputLimit bounds compute transport without trimming stored vocabulary.
	ErrTaxonomyComputeInputLimit = errors.New("taxonomy compute input exceeds processing limits")
	// ErrTaxonomyComputeUnavailable identifies an unavailable compute connection.
	ErrTaxonomyComputeUnavailable = errors.New("taxonomy compute service unavailable")
	// ErrTaxonomyComputeInvalidResponse rejects untrusted results without echoing their content.
	ErrTaxonomyComputeInvalidResponse = errors.New("invalid taxonomy compute response")
	// ErrTaxonomyComputeResponseLimit bounds response parsing.
	ErrTaxonomyComputeResponseLimit = errors.New("taxonomy compute response exceeds processing limits")
)

type computeBuffer struct{ value bytes.Buffer }

func (b *computeBuffer) Write(value []byte) (int, error) {
	if len(value) > models.TaxonomyClassifyBodyBytes-b.value.Len() {
		return 0, ErrTaxonomyComputeInputLimit
	}

	count, _ := b.value.Write(value) // bytes.Buffer writes cannot return an error.

	return count, nil
}

func (b *computeBuffer) Bytes() []byte { return b.value.Bytes() }

// postCompute shares transport limits and safe errors across both bounded compute operations.
func (c *TaxonomyClient) postCompute(ctx context.Context, path string, input any) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, computeTransportError(err)
	}

	var body computeBuffer
	if err := json.MarshalWrite(&body,
		input,
		jsontext.EscapeForHTML(false),
		jsontext.EscapeForJS(false),
		jsontext.AllowInvalidUTF8(false)); err != nil {
		if errors.Is(err, ErrTaxonomyComputeInputLimit) {
			return nil, ErrTaxonomyComputeInputLimit
		}

		return nil, ErrTaxonomyComputeInvalidInput
	}

	endpoint, err := url.JoinPath(c.baseURL, path)
	if err != nil {
		return nil, ErrTaxonomyComputeUnavailable
	}

	ctx, cancel := context.WithTimeout(ctx, taxonomyComputeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body.Bytes()))
	if err != nil {
		return nil, ErrTaxonomyComputeUnavailable
	}

	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	if requestID := observability.RequestIDFromContext(ctx); requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
	}

	resp, err := c.computeHTTPClient.Do(req)
	if err != nil {
		return nil, computeTransportError(err)
	}

	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrTaxonomyServiceUnexpectedStatus, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, models.TaxonomyClassifyBodyBytes+1))
	if err != nil {
		return nil, computeTransportError(err)
	}

	if len(raw) > models.TaxonomyClassifyBodyBytes {
		return nil, ErrTaxonomyComputeResponseLimit
	}

	return raw, nil
}

func computeTransportError(err error) error {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return errors.Join(ErrTaxonomyComputeUnavailable, cause)
		}
	}

	return ErrTaxonomyComputeUnavailable
}
