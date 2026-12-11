package main

import (
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/formbricks/hub/internal/config"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func newTaxonomyJobServices(cfg *config.Config, db *pgxpool.Pool) (
	*service.TaxonomyClassificationDispatcher, *service.TaxonomyClassificationJobs, service.TaxonomyOrganizationPolicy, error,
) {
	if cfg.Taxonomy.ServiceURL == "" {
		return nil, nil, nil, nil
	}

	client, err := service.NewTaxonomyClient(service.TaxonomyClientConfig{
		ServiceURL: cfg.Taxonomy.ServiceURL, ServiceToken: cfg.Taxonomy.ServiceToken,
	}, nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("configure taxonomy classification: %w", err)
	}

	policy, err := service.NewTaxonomyOrganizationPolicy(cfg.Taxonomy.OrganizationPolicyURL, cfg.Taxonomy.OrganizationPolicyToken)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("configure taxonomy organization policy: %w", err)
	}

	jobs := repository.NewTaxonomyJobsRepository(db, cfg.Taxonomy.ProcessingLimits())

	return service.NewTaxonomyClassificationDispatcher(jobs, nil), service.NewTaxonomyClassificationJobs(jobs, client, policy), policy, nil
}

// Recovery is level-triggered: a missed tick cannot lose committed jobs or frozen input membership.
func taxonomyPeriodicJobs(enabled bool) []*river.PeriodicJob {
	if !enabled {
		return nil
	}

	return []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(time.Minute),
		func() (river.JobArgs, *river.InsertOpts) {
			args := service.TaxonomyDispatchArgs{}
			opts := args.InsertOpts()

			return args, &opts
		}, &river.PeriodicJobOpts{RunOnStart: true})}
}
