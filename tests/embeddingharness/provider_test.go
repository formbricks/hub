package embeddingharness

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/formbricks/hub/internal/models"
)

const (
	modelName      = "embedding-harness-v1"
	rateLimitInput = "synthetic-rate-limit-"
	retryAfter     = 8 * time.Second
)

type providerStats struct {
	Requests           int `json:"requests"`
	Inputs             int `json:"inputs"`
	LargestBatch       int `json:"largest_batch"`
	LargestInputBytes  int `json:"largest_input_bytes"`
	AuthRejected       int `json:"auth_rejected"`
	RateLimitedBatches int `json:"rate_limited_batches"`
	EarlyRetries       int `json:"early_retries"`
}

type syntheticProvider struct {
	mu           sync.Mutex
	key          string
	policyKey    string
	tenants      [2]string
	authorized   bool
	armRateLimit bool
	stats        providerStats
	limitedUntil time.Time
	limited      map[string]bool
	inputCalls   map[string]int
}

func (p *syntheticProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/organization-policy" {
		p.organizationPolicy(w, r)

		return
	}

	var request struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}

	if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" ||
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request) != nil || request.Model != modelName {
		http.Error(w, "unexpected embedding request", http.StatusBadRequest)

		return
	}

	var inputs []string
	if !strings.HasPrefix(string(request.Input), "[") {
		var input string
		if err := json.Unmarshal(request.Input, &input); err != nil {
			http.Error(w, "invalid input", http.StatusBadRequest)

			return
		}

		inputs = []string{input}
	} else if err := json.Unmarshal(request.Input, &inputs); err != nil {
		http.Error(w, "invalid batch", http.StatusBadRequest)

		return
	}

	w.Header().Set("Content-Type", "application/json")

	switch p.recordRequest(inputs, r.Header.Get("Authorization")) {
	case http.StatusUnauthorized:
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"synthetic auth failure","code":"invalid_api_key"}}`))
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())))
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"synthetic rate limit","code":"rate_limit_exceeded"}}`))
	default:
		writeEmbeddings(w, len(inputs))
	}
}

func (p *syntheticProvider) authorize() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.authorized = true
}

func (p *syntheticProvider) startFault() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.armRateLimit = true
}

func (p *syntheticProvider) snapshot() providerStats {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.stats
}

func (p *syntheticProvider) callsFor(input string) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.inputCalls[input]
}

func (p *syntheticProvider) organizationPolicy(w http.ResponseWriter, r *http.Request) {
	tenant := r.URL.Query().Get("tenant_id")
	if r.Header.Get("Authorization") != "Bearer "+p.policyKey || (tenant != p.tenants[0] && tenant != p.tenants[1]) {
		http.Error(w, "unknown synthetic tenant or policy token", http.StatusForbidden)

		return
	}

	if err := json.NewEncoder(w).Encode(struct {
		TenantID string `json:"tenant_id"`
		Enabled  bool   `json:"enabled"`
	}{TenantID: tenant, Enabled: true}); err != nil {
		http.Error(w, "write synthetic policy", http.StatusInternalServerError)
	}
}

func (p *syntheticProvider) recordRequest(inputs []string, authorization string) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.stats.Requests++
	p.stats.Inputs += len(inputs)
	p.stats.LargestBatch = max(p.stats.LargestBatch, len(inputs))

	if !p.authorized || authorization != "Bearer "+p.key {
		p.stats.AuthRejected++

		return http.StatusUnauthorized
	}

	now := time.Now()
	shouldLimit := false

	for _, input := range inputs {
		p.stats.LargestInputBytes = max(p.stats.LargestInputBytes, len(input))
		p.inputCalls[input]++

		if p.limited[input] && now.Before(p.limitedUntil) {
			p.stats.EarlyRetries++
		}

		shouldLimit = shouldLimit || strings.Contains(input, rateLimitInput)
	}

	if p.armRateLimit && shouldLimit && len(inputs) > 1 && p.stats.RateLimitedBatches == 0 {
		p.stats.RateLimitedBatches++
		p.limitedUntil = now.Add(retryAfter)

		for _, input := range inputs {
			p.limited[input] = true
		}

		return http.StatusTooManyRequests
	}

	return http.StatusOK
}

func writeEmbeddings(w http.ResponseWriter, count int) {
	type embedding struct {
		Index     int   `json:"index"`
		Embedding []int `json:"embedding"`
	}

	vector := make([]int, models.EmbeddingVectorDimensions)
	vector[0] = 1
	data := make([]embedding, count)

	for index := range data {
		data[index] = embedding{Index: index, Embedding: vector}
	}

	if err := json.NewEncoder(w).Encode(struct {
		Model string      `json:"model"`
		Data  []embedding `json:"data"`
	}{Model: modelName, Data: data}); err != nil {
		http.Error(w, "write synthetic vectors", http.StatusInternalServerError)
	}
}
