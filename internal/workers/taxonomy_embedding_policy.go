package workers

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/formbricks/hub/internal/service"
)

const (
	taxonomyPolicyDenialLimit   = 1024
	taxonomyPolicyBackoffFactor = 2
	taxonomyPolicyMaximumPause  = 8 * time.Minute
)

type taxonomyPolicyDenial struct {
	until   time.Time
	backoff time.Duration
}

// Only refusals are cached. Every admitted embedding checks current policy, so a cached
// approval can never authorize a provider call after an organization disables AI.
type taxonomyEmbeddingPolicy struct {
	read    service.TaxonomyOrganizationPolicy
	now     func() time.Time
	mu      sync.Mutex
	denied  map[string]taxonomyPolicyDenial
	loading singleflight.Group
}

func (p *taxonomyEmbeddingPolicy) pause(ctx context.Context, tenant string) time.Duration {
	if p == nil || p.read == nil {
		return taxonomyEmbeddingPolicySnooze
	}

	if delay := p.cachedPause(tenant); delay > 0 {
		return delay
	}

	loaded := p.loading.DoChan(tenant, func() (any, error) {
		if delay := p.cachedPause(tenant); delay > 0 {
			return delay, nil
		}

		allowed, err := p.read(ctx, tenant)
		p.mu.Lock()
		defer p.mu.Unlock()

		if err == nil && allowed {
			delete(p.denied, tenant)

			return time.Duration(0), nil
		}

		previous, exists := p.denied[tenant]
		if !exists && len(p.denied) >= taxonomyPolicyDenialLimit {
			var oldest string
			for key, denial := range p.denied {
				if oldest == "" || denial.until.Before(p.denied[oldest].until) {
					oldest = key
				}
			}

			delete(p.denied, oldest)
		}

		delay := taxonomyEmbeddingPolicySnooze
		if exists {
			delay = min(previous.backoff*taxonomyPolicyBackoffFactor, taxonomyPolicyMaximumPause)
		}

		p.denied[tenant] = taxonomyPolicyDenial{until: p.now().Add(delay), backoff: delay}

		return delay, nil
	})
	select {
	case result := <-loaded:
		return result.Val.(time.Duration)
	case <-ctx.Done():
		return taxonomyEmbeddingPolicySnooze
	}
}

func (p *taxonomyEmbeddingPolicy) cachedPause(tenant string) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()

	return max(0, p.denied[tenant].until.Sub(p.now()))
}
