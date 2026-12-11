package service

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	errTaxonomyOrganizationPolicyURL   = errors.New("invalid TAXONOMY_ORGANIZATION_POLICY_URL: use an absolute HTTP(S) endpoint")
	errTaxonomyOrganizationPolicyToken = errors.New("TAXONOMY_ORGANIZATION_POLICY_TOKEN is required")
)

const (
	maxOrganizationPolicyBytes = 4096
	organizationPolicyTimeout  = 5 * time.Second
)

// NewTaxonomyOrganizationPolicy reads current application policy before every compute reservation.
// Missing configuration cannot start a directory-classification worker; no stale policy is cached.
func NewTaxonomyOrganizationPolicy(endpoint, token string) (TaxonomyOrganizationPolicy, error) {
	target, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || target.Host == "" || (target.Scheme != "https" && target.Scheme != "http") ||
		target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return nil, errTaxonomyOrganizationPolicyURL
	}

	if target.Scheme == "http" && !internalOrganizationPolicyHost(target.Hostname()) {
		return nil, errTaxonomyOrganizationPolicyURL
	}

	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errTaxonomyOrganizationPolicyToken
	}

	client := &http.Client{
		Timeout:       organizationPolicyTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	return func(ctx context.Context, tenant string) (bool, error) {
		location := *target
		query := location.Query()
		query.Set("tenant_id", tenant)
		location.RawQuery = query.Encode()

		request, err := http.NewRequestWithContext(ctx, http.MethodGet, location.String(), nil)
		if err != nil {
			return false, ErrTaxonomyOrganizationAIPaused
		}

		request.Header.Set("Authorization", "Bearer "+token)

		response, err := client.Do(request)
		if err != nil {
			return false, ErrTaxonomyOrganizationAIPaused
		}

		defer func() { _ = response.Body.Close() }()

		if response.StatusCode != http.StatusOK {
			return false, ErrTaxonomyOrganizationAIPaused
		}

		body, err := io.ReadAll(io.LimitReader(response.Body, maxOrganizationPolicyBytes+1))
		if err != nil || len(body) > maxOrganizationPolicyBytes {
			return false, ErrTaxonomyOrganizationAIPaused
		}

		var policy struct {
			TenantID string `json:"tenant_id"`
			Enabled  *bool  `json:"enabled"`
		}

		if json.Unmarshal(body, &policy, json.RejectUnknownMembers(true), jsontext.AllowInvalidUTF8(false)) != nil ||
			policy.TenantID != tenant || policy.Enabled == nil {
			return false, ErrTaxonomyOrganizationAIPaused
		}

		return *policy.Enabled, nil
	}, nil
}

// Cleartext is limited to explicit internal service names/private addresses; public callbacks require TLS.
func internalOrganizationPolicyHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsLoopback() || ip.IsPrivate()
	}

	return host == "localhost" || (!strings.Contains(host, ".") && host != "") ||
		strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".svc.cluster.local")
}

func requireTaxonomyOrganizationAI(ctx context.Context, policy TaxonomyOrganizationPolicy, tenant string) error {
	if policy == nil {
		return ErrTaxonomyOrganizationAIPaused
	}

	allowed, err := policy(ctx, tenant)
	if err != nil || !allowed {
		return ErrTaxonomyOrganizationAIPaused
	}

	return nil
}
