package config

import "testing"

func TestLoadRejectsUnboundedTaxonomyProcessingWindows(t *testing.T) {
	t.Setenv("API_KEY", "synthetic-budget-config")
	t.Setenv("DATABASE_URL", "postgres://localhost/hub_budget_config")

	for _, entry := range []struct{ key, value string }{
		{"TAXONOMY_PROCESSING_MAX_BATCHES", "0"},
		{"TAXONOMY_PROCESSING_MAX_BATCHES", "-1"},
		{"TAXONOMY_PROCESSING_MAX_BATCHES", "100001"},
		{"TAXONOMY_PROCESSING_MAX_ACTIVE_SECONDS", "0"},
		{"TAXONOMY_PROCESSING_MAX_ACTIVE_SECONDS", "-1"},
		{"TAXONOMY_PROCESSING_MAX_ACTIVE_SECONDS", "86401"},
	} {
		t.Run(entry.key+"="+entry.value, func(t *testing.T) {
			t.Setenv("TAXONOMY_PROCESSING_MAX_BATCHES", "1000")
			t.Setenv("TAXONOMY_PROCESSING_MAX_ACTIVE_SECONDS", "1800")
			t.Setenv(entry.key, entry.value)

			if _, err := Load(); err == nil {
				t.Fatal("an invalid processing window must refuse startup")
			}
		})
	}
}

func TestLoadFreezesExplicitAndDefaultTaxonomyProcessingPolicy(t *testing.T) {
	t.Setenv("API_KEY", "synthetic-budget-config")
	t.Setenv("DATABASE_URL", "postgres://localhost/hub_budget_config")
	t.Setenv("TAXONOMY_PROCESSING_MAX_BATCHES", "2")
	t.Setenv("TAXONOMY_PROCESSING_MAX_ACTIVE_SECONDS", "3")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}

	limits := cfg.Taxonomy.ProcessingLimits()
	if limits.MaxComputeBatches != 2 || limits.MaxActiveComputeSeconds != 3 {
		t.Fatalf("unexpected explicit processing policy: %+v", limits)
	}

	unsetEnv(t, "TAXONOMY_PROCESSING_MAX_BATCHES", "TAXONOMY_PROCESSING_MAX_ACTIVE_SECONDS")

	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}

	limits = cfg.Taxonomy.ProcessingLimits()
	if limits.MaxComputeBatches != 1000 || limits.MaxActiveComputeSeconds != 1800 {
		t.Fatalf("unexpected default processing policy: %+v", limits)
	}
}
