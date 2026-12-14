package config

import (
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	tests := []struct {
		name              string
		databaseURL       string
		port              string
		publicBaseURL     string
		setDatabaseURL    bool
		setPort           bool
		setPublicBaseURL  bool
		wantDatabaseURL   string
		wantPort          string
		wantPublicBaseURL string
	}{
		{
			name:              "returns default values when no environment variables set",
			databaseURL:       "",
			port:              "",
			publicBaseURL:     "",
			setDatabaseURL:    false,
			setPort:           false,
			setPublicBaseURL:  false,
			wantDatabaseURL:   "postgres://postgres:postgres@localhost:5432/test_db?sslmode=disable",
			wantPort:          "8080",
			wantPublicBaseURL: "",
		},
		{
			name:              "returns custom DATABASE_URL when set",
			databaseURL:       "postgres://custom:password@localhost:5432/custom_db",
			port:              "",
			publicBaseURL:     "",
			setDatabaseURL:    true,
			setPort:           false,
			setPublicBaseURL:  false,
			wantDatabaseURL:   "postgres://custom:password@localhost:5432/custom_db",
			wantPort:          "8080",
			wantPublicBaseURL: "",
		},
		{
			name:              "returns custom PORT when set",
			databaseURL:       "",
			port:              "3000",
			publicBaseURL:     "",
			setDatabaseURL:    false,
			setPort:           true,
			setPublicBaseURL:  false,
			wantDatabaseURL:   "postgres://postgres:postgres@localhost:5432/test_db?sslmode=disable",
			wantPort:          "3000",
			wantPublicBaseURL: "",
		},
		{
			name:              "returns custom values for both when set",
			databaseURL:       "postgres://custom:password@localhost:5432/custom_db",
			port:              "3000",
			publicBaseURL:     "",
			setDatabaseURL:    true,
			setPort:           true,
			setPublicBaseURL:  false,
			wantDatabaseURL:   "postgres://custom:password@localhost:5432/custom_db",
			wantPort:          "3000",
			wantPublicBaseURL: "",
		},
		{
			name:              "normalizes PUBLIC_BASE_URL when set",
			databaseURL:       "",
			port:              "",
			publicBaseURL:     "https://hub.example.com/root/",
			setDatabaseURL:    false,
			setPort:           false,
			setPublicBaseURL:  true,
			wantDatabaseURL:   "postgres://postgres:postgres@localhost:5432/test_db?sslmode=disable",
			wantPort:          "8080",
			wantPublicBaseURL: "https://hub.example.com/root",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setOrUnsetEnv(t, "DATABASE_URL", tt.databaseURL, tt.setDatabaseURL)
			setOrUnsetEnv(t, "PORT", tt.port, tt.setPort)
			setOrUnsetEnv(t, "PUBLIC_BASE_URL", tt.publicBaseURL, tt.setPublicBaseURL)

			cfg, err := Load()
			if err != nil {
				t.Errorf("Load() error = %v, want nil", err)

				return
			}

			if cfg.Database.URL != tt.wantDatabaseURL {
				t.Errorf("Load() Database.URL = %v, want %v", cfg.Database.URL, tt.wantDatabaseURL)
			}

			if cfg.Server.Port != tt.wantPort {
				t.Errorf("Load() Server.Port = %v, want %v", cfg.Server.Port, tt.wantPort)
			}

			if cfg.Server.PublicBaseURL != tt.wantPublicBaseURL {
				t.Errorf("Load() Server.PublicBaseURL = %v, want %v", cfg.Server.PublicBaseURL, tt.wantPublicBaseURL)
			}
		})
	}
}

//nolint:usetesting // These table tests intentionally exercise truly unset env vars.
func setOrUnsetEnv(t *testing.T, key, value string, set bool) {
	t.Helper()

	originalValue, hadOriginalValue := os.LookupEnv(key)
	if set {
		if err := os.Setenv(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	} else if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}

	t.Cleanup(func() {
		if hadOriginalValue {
			if err := os.Setenv(key, originalValue); err != nil {
				t.Fatalf("restore %s: %v", key, err)
			}

			return
		}

		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("restore unset %s: %v", key, err)
		}
	})
}

// enrichmentEnvPrefixes names the env prefix of each enrichment type with its own Google Cloud
// project and location.
var enrichmentEnvPrefixes = []string{"EMBEDDING", "TRANSLATION", "SENTIMENT", "EMOTIONS"}

// unsetEnv clears keys for the duration of the test, so a test that asserts a default or a
// fallback does not inherit a value from the developer's environment or .env (ENG-2277).
func unsetEnv(t *testing.T, keys ...string) {
	t.Helper()

	for _, key := range keys {
		setOrUnsetEnv(t, key, "", false)
	}
}

// TestLoadAlwaysReturnsNilError cannot use t.Parallel() because it uses t.Setenv (Go restriction).
func TestLoadAlwaysReturnsNilError(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Errorf("Load() error = %v, want nil", err)
	}

	if cfg == nil {
		t.Error("Load() config = nil, want non-nil config")
	}
}

func TestLoad_WebhookDeliveryMaxAttempts(t *testing.T) {
	t.Run("default is 3 when unset", func(t *testing.T) {
		unsetEnv(t, "WEBHOOK_DELIVERY_MAX_ATTEMPTS")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Webhook.DeliveryMaxAttempts != 3 {
			t.Errorf("Webhook.DeliveryMaxAttempts = %d, want 3", cfg.Webhook.DeliveryMaxAttempts)
		}
	})

	t.Run("override via WEBHOOK_DELIVERY_MAX_ATTEMPTS", func(t *testing.T) {
		t.Setenv("WEBHOOK_DELIVERY_MAX_ATTEMPTS", "5")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Webhook.DeliveryMaxAttempts != 5 {
			t.Errorf("Webhook.DeliveryMaxAttempts = %d, want 5", cfg.Webhook.DeliveryMaxAttempts)
		}
	})

	t.Run("validation error when <= 0", func(t *testing.T) {
		t.Setenv("WEBHOOK_DELIVERY_MAX_ATTEMPTS", "0")

		_, err := Load()
		if err == nil {
			t.Error("Load() error = nil, want error for WEBHOOK_DELIVERY_MAX_ATTEMPTS <= 0")
		}
	})

	t.Run("non-numeric returns error", func(t *testing.T) {
		t.Setenv("WEBHOOK_DELIVERY_MAX_ATTEMPTS", "x")

		_, err := Load()
		if err == nil {
			t.Error("Load() error = nil, want error for invalid WEBHOOK_DELIVERY_MAX_ATTEMPTS")
		}
	})
}

func TestLoad_TenantSettingsCacheSize(t *testing.T) {
	t.Run("explicit 0 disables and is not reset to the default", func(t *testing.T) {
		t.Setenv("API_KEY", "test-api-key")
		t.Setenv("TENANT_SETTINGS_CACHE_SIZE", "0")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.TenantSettingsCache.Size != 0 {
			t.Fatalf("Size = %d, want 0 (explicit 0 disables the cache, must not default to 2048)",
				cfg.TenantSettingsCache.Size)
		}
	})

	t.Run("unset applies the default", func(t *testing.T) {
		t.Setenv("API_KEY", "test-api-key")
		unsetEnv(t, "TENANT_SETTINGS_CACHE_SIZE")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.TenantSettingsCache.Size != 2048 {
			t.Fatalf("Size = %d, want 2048 (default when unset)", cfg.TenantSettingsCache.Size)
		}
	})
}

// TestLoad_EnrichmentInputCaps covers the ENG-3908 knobs: each enrichment gets its own byte cap,
// with embeddings tighter than the classify pipelines because it is the only one whose model
// refuses an over-long input outright.
func TestLoad_EnrichmentInputCaps(t *testing.T) {
	t.Run("defaults when unset", func(t *testing.T) {
		setOrUnsetEnv(t, "EMBEDDING_MAX_INPUT_BYTES", "", false)
		setOrUnsetEnv(t, "TRANSLATION_MAX_INPUT_BYTES", "", false)
		setOrUnsetEnv(t, "SENTIMENT_MAX_INPUT_BYTES", "", false)
		setOrUnsetEnv(t, "EMOTIONS_MAX_INPUT_BYTES", "", false)

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Embedding.MaxInputBytes != 12000 {
			t.Errorf("Embedding.MaxInputBytes = %d, want 12000", cfg.Embedding.MaxInputBytes)
		}

		for name, got := range map[string]int{
			"Translation": cfg.Translation.MaxInputBytes,
			"Sentiment":   cfg.Sentiment.MaxInputBytes,
			"Emotions":    cfg.Emotions.MaxInputBytes,
		} {
			if got != 24000 {
				t.Errorf("%s.MaxInputBytes = %d, want 24000", name, got)
			}
		}
	})

	t.Run("explicit 0 means unlimited and is not reset to the default", func(t *testing.T) {
		// 0 is a real setting (no cap at all), so the "unset" case cannot be told from it by value
		// alone — the loader has to consult the environment, and this is the test that holds it to
		// that. Silently defaulting an explicit 0 would re-impose a cap the operator turned off.
		setOrUnsetEnv(t, "EMBEDDING_MAX_INPUT_BYTES", "0", true)

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Embedding.MaxInputBytes != 0 {
			t.Errorf("Embedding.MaxInputBytes = %d, want 0 (explicit 0 = unlimited)", cfg.Embedding.MaxInputBytes)
		}
	})

	t.Run("an explicit cap is honoured", func(t *testing.T) {
		setOrUnsetEnv(t, "TRANSLATION_MAX_INPUT_BYTES", "4096", true)

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Translation.MaxInputBytes != 4096 {
			t.Errorf("Translation.MaxInputBytes = %d, want 4096", cfg.Translation.MaxInputBytes)
		}
	})

	t.Run("a negative cap is rejected rather than read as unlimited", func(t *testing.T) {
		setOrUnsetEnv(t, "SENTIMENT_MAX_INPUT_BYTES", "-1", true)

		if _, err := Load(); !errors.Is(err, ErrInvalidSentimentMaxInputBytes) {
			t.Errorf("Load() error = %v, want %v", err, ErrInvalidSentimentMaxInputBytes)
		}
	})

	t.Run("a cap below one rune is rejected", func(t *testing.T) {
		// Such a cap cuts a record that starts with a longer rune to nothing, which would hand the
		// enrichment empty text for a record that has some.
		setOrUnsetEnv(t, "EMOTIONS_MAX_INPUT_BYTES", "2", true)

		if _, err := Load(); !errors.Is(err, ErrInvalidEmotionsMaxInputBytes) {
			t.Errorf("Load() error = %v, want %v", err, ErrInvalidEmotionsMaxInputBytes)
		}
	})
}

func TestLoad_EmbeddingGoogleCloudProject(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("EMBEDDING_GOOGLE_CLOUD_PROJECT", "my-google-cloud-project")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Embedding.GoogleCloudProject != "my-google-cloud-project" {
		t.Errorf("Embedding.GoogleCloudProject = %q, want my-google-cloud-project", cfg.Embedding.GoogleCloudProject)
	}
}

func TestLoad_EmbeddingGoogleCloudProject_fallback(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "fallback-project")
	unsetEnv(t, "EMBEDDING_GOOGLE_CLOUD_PROJECT")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Embedding.GoogleCloudProject != "fallback-project" {
		t.Errorf("Embedding.GoogleCloudProject = %q, want fallback-project", cfg.Embedding.GoogleCloudProject)
	}
}

func TestLoad_Sentiment(t *testing.T) {
	t.Run("enabled when provider and model are both set", func(t *testing.T) {
		t.Setenv("API_KEY", "test-api-key")
		t.Setenv("SENTIMENT_PROVIDER", "openai")
		t.Setenv("SENTIMENT_MODEL", "gpt-4o-mini")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Sentiment.Provider != "openai" || cfg.Sentiment.Model != "gpt-4o-mini" {
			t.Errorf("Sentiment = %+v, want provider openai / model gpt-4o-mini", cfg.Sentiment)
		}

		if !cfg.Sentiment.Enabled() {
			t.Error("Sentiment.Enabled() = false, want true when provider and model are set")
		}
	})

	t.Run("disabled when model is unset", func(t *testing.T) {
		t.Setenv("API_KEY", "test-api-key")
		t.Setenv("SENTIMENT_PROVIDER", "openai")
		unsetEnv(t, "SENTIMENT_MODEL")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Sentiment.Enabled() {
			t.Error("Sentiment.Enabled() = true, want false when model is unset")
		}
	})
}

func TestLoad_EmbeddingGoogleCloudLocation(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("EMBEDDING_GOOGLE_CLOUD_LOCATION", "europe-west3")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Embedding.GoogleCloudLocation != "europe-west3" {
		t.Errorf("Embedding.GoogleCloudLocation = %q, want europe-west3", cfg.Embedding.GoogleCloudLocation)
	}
}

func TestLoad_EmbeddingGoogleCloudLocation_fallback(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "europe-west1")
	unsetEnv(t, "EMBEDDING_GOOGLE_CLOUD_LOCATION")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Embedding.GoogleCloudLocation != "europe-west1" {
		t.Errorf("Embedding.GoogleCloudLocation = %q, want europe-west1", cfg.Embedding.GoogleCloudLocation)
	}
}

func TestLoad_EmbeddingGoogleCloudProject_precedence(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("EMBEDDING_GOOGLE_CLOUD_PROJECT", "explicit-project")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "fallback-project")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Embedding.GoogleCloudProject != "explicit-project" {
		t.Errorf("Embedding.GoogleCloudProject = %q, want explicit-project", cfg.Embedding.GoogleCloudProject)
	}
}

func TestLoad_EmbeddingGoogleCloudLocation_precedence(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("EMBEDDING_GOOGLE_CLOUD_LOCATION", "explicit-location")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "fallback-location")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Embedding.GoogleCloudLocation != "explicit-location" {
		t.Errorf("Embedding.GoogleCloudLocation = %q, want explicit-location (EMBEDDING_* overrides GOOGLE_*)",
			cfg.Embedding.GoogleCloudLocation)
	}
}

func TestLoad_EmbeddingBaseURL(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("EMBEDDING_BASE_URL", "https://embeddings.example.com/v1/")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Embedding.BaseURL != "https://embeddings.example.com/v1" {
		t.Errorf("Embedding.BaseURL = %q, want https://embeddings.example.com/v1", cfg.Embedding.BaseURL)
	}
}

func TestLoad_EmbeddingBatchSettings(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("EMBEDDING_BATCH_SIZE", "8")
	t.Setenv("EMBEDDING_BATCH_MAX_WAIT_MS", "37")
	t.Setenv("EMBEDDING_BATCH_MAX_IN_FLIGHT", "3")
	t.Setenv("EMBEDDING_HTTP_DISABLE_KEEP_ALIVES", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Embedding.BatchSize != 8 {
		t.Errorf("Embedding.BatchSize = %d, want 8", cfg.Embedding.BatchSize)
	}

	if cfg.Embedding.BatchMaxWaitMs != 37 {
		t.Errorf("Embedding.BatchMaxWaitMs = %d, want 37", cfg.Embedding.BatchMaxWaitMs)
	}

	if cfg.Embedding.BatchMaxInFlight != 3 {
		t.Errorf("Embedding.BatchMaxInFlight = %d, want 3", cfg.Embedding.BatchMaxInFlight)
	}

	if !cfg.Embedding.HTTPDisableKeepAlives {
		t.Error("Embedding.HTTPDisableKeepAlives = false, want true")
	}
}

func TestLoad_EmbeddingRecoverySettings(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("EMBEDDING_MAX_ATTEMPTS", "7")
	t.Setenv("EMBEDDING_JOB_TIMEOUT_SECONDS", "75")
	t.Setenv("EMBEDDING_RECONCILE_ENABLED", "true")
	t.Setenv("EMBEDDING_RECONCILE_INTERVAL_SECONDS", "240")
	t.Setenv("EMBEDDING_RECONCILE_RETRY_AFTER_SECONDS", "600")
	t.Setenv("EMBEDDING_RECONCILE_TARGET_DEPTH", "64")
	t.Setenv("EMBEDDING_RECONCILE_MAX_CONCURRENT", "2")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Embedding.MaxAttempts != 7 || cfg.Embedding.JobTimeout.Duration() != 75*time.Second {
		t.Errorf("Embedding attempt/timeout = (%d, %v), want (7, 75s)",
			cfg.Embedding.MaxAttempts, cfg.Embedding.JobTimeout.Duration())
	}

	if !cfg.Embedding.ReconcileEnabled || cfg.Embedding.ReconcileInterval.Duration() != 4*time.Minute ||
		cfg.Embedding.ReconcileRetryAfter.Duration() != 10*time.Minute ||
		cfg.Embedding.ReconcileTargetDepth != 64 || cfg.Embedding.ReconcileMaxConcurrent != 2 {
		t.Errorf("Embedding reconcile settings = (%v, %v, %v, %d, %d), want (true, 4m, 10m, 64, 2)",
			cfg.Embedding.ReconcileEnabled, cfg.Embedding.ReconcileInterval.Duration(),
			cfg.Embedding.ReconcileRetryAfter.Duration(),
			cfg.Embedding.ReconcileTargetDepth, cfg.Embedding.ReconcileMaxConcurrent)
	}
}

func TestLoad_EmbeddingBaseURLValidation(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "rejects relative url", value: "/v1"},
		{name: "rejects unsupported scheme", value: "ftp://embeddings.example.com/v1"},
		{name: "rejects query", value: "https://embeddings.example.com/v1?x=1"},
		{name: "rejects fragment", value: "https://embeddings.example.com/v1#frag"},
		{name: "rejects user info", value: "https://user:pass@embeddings.example.com/v1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("EMBEDDING_BASE_URL", tt.value)

			_, err := Load()
			if err == nil {
				t.Fatalf("Load() error = nil, want error")
			}

			if !errors.Is(err, ErrInvalidEmbeddingBaseURL) {
				t.Fatalf("Load() error = %v, want %v", err, ErrInvalidEmbeddingBaseURL)
			}
		})
	}
}

func TestLoad_TranslationDefaultLanguage(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("TRANSLATION_DEFAULT_LANGUAGE", "en-us")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Translation.DefaultLanguage != "en-US" {
		t.Errorf("Translation.DefaultLanguage = %q, want en-US (canonicalized)", cfg.Translation.DefaultLanguage)
	}
}

func TestLoad_TranslationDefaultLanguageValidation(t *testing.T) {
	t.Setenv("TRANSLATION_DEFAULT_LANGUAGE", "!!!not-a-locale")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() error = nil, want error")
	}

	if !errors.Is(err, ErrInvalidTranslationDefaultLanguage) {
		t.Fatalf("Load() error = %v, want %v", err, ErrInvalidTranslationDefaultLanguage)
	}
}

func TestLoad_TaxonomyConfig(t *testing.T) {
	t.Setenv("TAXONOMY_SERVICE_URL", "https://taxonomy.example.com/root/")
	t.Setenv("TAXONOMY_SERVICE_TOKEN", "taxonomy-service-token")
	t.Setenv("HUB_INTERNAL_API_TOKEN", "hub-internal-token")
	t.Setenv("TAXONOMY_EMBEDDING_MODEL", "taxonomy:test-model:translated-v1")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Taxonomy.ServiceURL != "https://taxonomy.example.com/root" {
		t.Errorf("Taxonomy.ServiceURL = %q, want https://taxonomy.example.com/root", cfg.Taxonomy.ServiceURL)
	}

	if cfg.Taxonomy.ServiceToken != "taxonomy-service-token" {
		t.Errorf("Taxonomy.ServiceToken = %q, want taxonomy-service-token", cfg.Taxonomy.ServiceToken)
	}

	if cfg.Taxonomy.HubInternalAPIToken != "hub-internal-token" {
		t.Errorf("Taxonomy.HubInternalAPIToken = %q, want hub-internal-token", cfg.Taxonomy.HubInternalAPIToken)
	}

	if cfg.Taxonomy.EmbeddingModel != "taxonomy:test-model:translated-v1" {
		t.Errorf("Taxonomy.EmbeddingModel = %q, want taxonomy:test-model:translated-v1", cfg.Taxonomy.EmbeddingModel)
	}
}

func TestLoad_TaxonomyEmbeddingModelMustDifferFromEmbeddingModel(t *testing.T) {
	t.Setenv("EMBEDDING_MODEL", "shared-model")
	t.Setenv("TAXONOMY_EMBEDDING_MODEL", " shared-model ")

	_, err := Load()
	if !errors.Is(err, ErrTaxonomyEmbeddingModelCollision) {
		t.Fatalf("Load() error = %v, want ErrTaxonomyEmbeddingModelCollision", err)
	}
}

func TestLoad_TenantDataPurgeLockTimeout(t *testing.T) {
	tests := []struct {
		name  string
		value string
		set   bool
		want  time.Duration
	}{
		{name: "defaults to 5 seconds", set: false, want: 5 * time.Second},
		{name: "honors env override", value: "9", set: true, want: 9 * time.Second},
		{name: "coerces zero to default", value: "0", set: true, want: 5 * time.Second},
		{name: "coerces negative to default", value: "-3", set: true, want: 5 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv("TENANT_PURGE_LOCK_TIMEOUT_SECONDS", tt.value)
			} else {
				unsetEnv(t, "TENANT_PURGE_LOCK_TIMEOUT_SECONDS")
			}

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}

			if got := cfg.TenantData.PurgeLockTimeout.Duration(); got != tt.want {
				t.Errorf("TenantData.PurgeLockTimeout = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoad_TaxonomyServiceURLValidation(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "rejects relative url", value: "/taxonomy"},
		{name: "rejects unsupported scheme", value: "ftp://taxonomy.example.com"},
		{name: "rejects query", value: "https://taxonomy.example.com?x=1"},
		{name: "rejects fragment", value: "https://taxonomy.example.com#frag"},
		{name: "rejects user info", value: "https://user:pass@taxonomy.example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TAXONOMY_SERVICE_URL", tt.value)

			_, err := Load()
			if err == nil {
				t.Fatalf("Load() error = nil, want error")
			}

			if !errors.Is(err, ErrInvalidTaxonomyServiceURL) {
				t.Fatalf("Load() error = %v, want %v", err, ErrInvalidTaxonomyServiceURL)
			}
		})
	}
}

func TestLoad_PublicBaseURLValidation(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "rejects relative url", value: "/hub"},
		{name: "rejects unsupported scheme", value: "ftp://hub.example.com"},
		{name: "rejects query", value: "https://hub.example.com?x=1"},
		{name: "rejects fragment", value: "https://hub.example.com#frag"},
		{name: "rejects user info", value: "https://user:pass@hub.example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PUBLIC_BASE_URL", tt.value)

			_, err := Load()
			if err == nil {
				t.Fatalf("Load() error = nil, want error")
			}

			if !errors.Is(err, ErrInvalidPublicBaseURL) {
				t.Fatalf("Load() error = %v, want %v", err, ErrInvalidPublicBaseURL)
			}
		})
	}
}

func TestDatabasePoolConfig(t *testing.T) {
	cfg := &DatabaseConfig{
		MaxConns:          25,
		MinConns:          2,
		MaxConnLifetime:   DurationSec(30 * time.Second),
		MaxConnIdleTime:   DurationSec(15 * time.Second),
		HealthCheckPeriod: DurationSec(10 * time.Second),
		ConnectTimeout:    DurationSec(5 * time.Second),
	}

	got := cfg.PoolConfig()

	if got.MaxConns != cfg.MaxConns {
		t.Errorf("PoolConfig().MaxConns = %d, want %d", got.MaxConns, cfg.MaxConns)
	}

	if got.MinConns != cfg.MinConns {
		t.Errorf("PoolConfig().MinConns = %d, want %d", got.MinConns, cfg.MinConns)
	}

	if got.MaxConnLifetime != cfg.MaxConnLifetime.Duration() {
		t.Errorf("PoolConfig().MaxConnLifetime = %v, want %v", got.MaxConnLifetime, cfg.MaxConnLifetime.Duration())
	}

	if got.MaxConnIdleTime != cfg.MaxConnIdleTime.Duration() {
		t.Errorf("PoolConfig().MaxConnIdleTime = %v, want %v", got.MaxConnIdleTime, cfg.MaxConnIdleTime.Duration())
	}

	if got.HealthCheckPeriod != cfg.HealthCheckPeriod.Duration() {
		t.Errorf("PoolConfig().HealthCheckPeriod = %v, want %v", got.HealthCheckPeriod, cfg.HealthCheckPeriod.Duration())
	}

	if got.ConnectTimeout != cfg.ConnectTimeout.Duration() {
		t.Errorf("PoolConfig().ConnectTimeout = %v, want %v", got.ConnectTimeout, cfg.ConnectTimeout.Duration())
	}
}

func TestDurationSecSetValue(t *testing.T) {
	var duration DurationSec

	if err := duration.SetValue(" 45 "); err != nil {
		t.Fatalf("SetValue() error = %v, want nil", err)
	}

	if duration.Duration() != 45*time.Second {
		t.Fatalf("Duration() = %v, want 45s", duration.Duration())
	}

	if err := duration.SetValue(""); err != nil {
		t.Fatalf("SetValue(\"\") error = %v, want nil", err)
	}

	if duration.Duration() != 45*time.Second {
		t.Fatalf("Duration() after empty value = %v, want 45s", duration.Duration())
	}

	if err := duration.SetValue("not-a-number"); err == nil {
		t.Fatal("SetValue() error = nil, want error")
	}
}

func TestApplyDefaults(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_PROJECT", "fallback-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "europe-west1")

	cfg := &Config{
		Webhook: WebhookConfig{
			EnqueueMaxRetries: -1,
		},
	}

	applyDefaults(cfg)

	if cfg.Server.Port != "8080" {
		t.Errorf("Server.Port = %q, want 8080", cfg.Server.Port)
	}

	if cfg.Server.LogLevel != "info" {
		t.Errorf("Server.LogLevel = %q, want info", cfg.Server.LogLevel)
	}

	if cfg.Server.ShutdownTimeout.Duration() != 30*time.Second {
		t.Errorf("Server.ShutdownTimeout = %v, want 30s", cfg.Server.ShutdownTimeout.Duration())
	}

	if cfg.Database.URL != DefaultDatabaseURL {
		t.Errorf("Database.URL = %q, want %q", cfg.Database.URL, DefaultDatabaseURL)
	}

	if cfg.Database.MaxConns != 25 {
		t.Errorf("Database.MaxConns = %d, want 25", cfg.Database.MaxConns)
	}

	if _, ok := cfg.Webhook.URLBlacklist["localhost"]; !ok {
		t.Error("Webhook.URLBlacklist missing localhost default")
	}

	if cfg.Webhook.HTTPTimeout.Duration() != 15*time.Second {
		t.Errorf("Webhook.HTTPTimeout = %v, want 15s", cfg.Webhook.HTTPTimeout.Duration())
	}

	if cfg.Webhook.EnqueueMaxRetries != 3 {
		t.Errorf("Webhook.EnqueueMaxRetries = %d, want 3", cfg.Webhook.EnqueueMaxRetries)
	}

	if cfg.Webhook.EnqueueInitialBackoffMs != 100 {
		t.Errorf("Webhook.EnqueueInitialBackoffMs = %d, want 100", cfg.Webhook.EnqueueInitialBackoffMs)
	}

	if cfg.Webhook.EnqueueMaxBackoffMs != 2000 {
		t.Errorf("Webhook.EnqueueMaxBackoffMs = %d, want 2000", cfg.Webhook.EnqueueMaxBackoffMs)
	}

	if cfg.Embedding.GoogleCloudProject != "fallback-project" {
		t.Errorf("Embedding.GoogleCloudProject = %q, want fallback-project", cfg.Embedding.GoogleCloudProject)
	}

	if cfg.Embedding.GoogleCloudLocation != "europe-west1" {
		t.Errorf("Embedding.GoogleCloudLocation = %q, want europe-west1", cfg.Embedding.GoogleCloudLocation)
	}

	if cfg.Embedding.MaxConcurrent != 5 {
		t.Errorf("Embedding.MaxConcurrent = %d, want 5", cfg.Embedding.MaxConcurrent)
	}

	if cfg.Embedding.MaxAttempts != 5 {
		t.Errorf("Embedding.MaxAttempts = %d, want 5", cfg.Embedding.MaxAttempts)
	}

	if cfg.Embedding.JobTimeout.Duration() != 60*time.Second {
		t.Errorf("Embedding.JobTimeout = %v, want 60s", cfg.Embedding.JobTimeout.Duration())
	}

	if cfg.Embedding.ReconcileInterval.Duration() != 5*time.Minute ||
		cfg.Embedding.ReconcileRetryAfter.Duration() != 15*time.Minute ||
		cfg.Embedding.ReconcileTargetDepth != 100 || cfg.Embedding.ReconcileMaxConcurrent != 1 {
		t.Errorf("Embedding reconcile defaults = (%v, %v, %d, %d), want (5m, 15m, 100, 1)",
			cfg.Embedding.ReconcileInterval.Duration(), cfg.Embedding.ReconcileRetryAfter.Duration(),
			cfg.Embedding.ReconcileTargetDepth,
			cfg.Embedding.ReconcileMaxConcurrent)
	}

	if cfg.Embedding.BatchSize != 1 || cfg.Embedding.BatchMaxWaitMs != 25 || cfg.Embedding.BatchMaxInFlight != 1 {
		t.Errorf("Embedding batch defaults = (%d, %d, %d), want (1, 25, 1)",
			cfg.Embedding.BatchSize, cfg.Embedding.BatchMaxWaitMs, cfg.Embedding.BatchMaxInFlight)
	}

	if cfg.Embedding.HTTPDisableKeepAlives {
		t.Error("Embedding.HTTPDisableKeepAlives = true, want false")
	}
}

func TestValidateRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr error
	}{
		{
			name: "webhook delivery max concurrent",
			mutate: func(cfg *Config) {
				cfg.Webhook.DeliveryMaxConcurrent = 0
			},
			wantErr: ErrWebhookDeliveryMaxConcurrent,
		},
		{
			name: "webhook delivery max attempts",
			mutate: func(cfg *Config) {
				cfg.Webhook.DeliveryMaxAttempts = 0
			},
			wantErr: ErrWebhookDeliveryMaxAttempts,
		},
		{
			name: "webhook fanout",
			mutate: func(cfg *Config) {
				cfg.Webhook.MaxFanOutPerEvent = 0
			},
			wantErr: ErrWebhookMaxFanOutPerEvent,
		},
		{
			name: "publisher buffer",
			mutate: func(cfg *Config) {
				cfg.MessagePublisher.BufferSize = 0
			},
			wantErr: ErrMessagePublisherQueueMaxSize,
		},
		{
			name: "publisher timeout",
			mutate: func(cfg *Config) {
				cfg.MessagePublisher.PerEventTimeoutSec = 0
			},
			wantErr: ErrMessagePublisherPerEventTimeout,
		},
		{
			name: "shutdown timeout",
			mutate: func(cfg *Config) {
				cfg.Server.ShutdownTimeout = 0
			},
			wantErr: ErrShutdownTimeoutSeconds,
		},
		{
			name: "webhook max count",
			mutate: func(cfg *Config) {
				cfg.Webhook.MaxCount = 0
			},
			wantErr: ErrWebhookMaxCount,
		},
		{
			name: "database min exceeds max",
			mutate: func(cfg *Config) {
				cfg.Database.MinConns = 3
			},
			wantErr: ErrDatabaseMinConnsExceedsMax,
		},
		{
			name: "invalid public base url",
			mutate: func(cfg *Config) {
				cfg.Server.PublicBaseURL = "https://hub.example.com?cache-poison=true"
			},
			wantErr: ErrInvalidPublicBaseURL,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validValidationConfig()
			tt.mutate(cfg)

			err := validate(cfg)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("validate() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateNormalizesPublicBaseURL(t *testing.T) {
	cfg := validValidationConfig()
	cfg.Server.PublicBaseURL = " https://hub.example.com/root/ "

	if err := validate(cfg); err != nil {
		t.Fatalf("validate() error = %v, want nil", err)
	}

	if cfg.Server.PublicBaseURL != "https://hub.example.com/root" {
		t.Fatalf("Server.PublicBaseURL = %q, want https://hub.example.com/root", cfg.Server.PublicBaseURL)
	}
}

func TestNormalizePublicBaseURL(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{
			name:  "trims spaces and root path",
			value: " https://hub.example.com/ ",
			want:  "https://hub.example.com",
		},
		{
			name:  "preserves configured path prefix",
			value: "http://hub.example.com/prefix///",
			want:  "http://hub.example.com/prefix",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeHTTPBaseURL(tt.value, ErrInvalidPublicBaseURL)
			if err != nil {
				t.Fatalf("normalizePublicBaseURL() error = %v, want nil", err)
			}

			if got != tt.want {
				t.Fatalf("normalizePublicBaseURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNormalizePublicBaseURLRejectsInvalidValues(t *testing.T) {
	for _, value := range []string{" ", "http://[::1", "hub.example.com"} {
		t.Run(value, func(t *testing.T) {
			_, err := normalizeHTTPBaseURL(value, ErrInvalidPublicBaseURL)
			if !errors.Is(err, ErrInvalidPublicBaseURL) {
				t.Fatalf("normalizePublicBaseURL() error = %v, want %v", err, ErrInvalidPublicBaseURL)
			}
		})
	}
}

func validValidationConfig() *Config {
	return &Config{
		Taxonomy: TaxonomyConfig{ProcessingMaxBatches: 1000, ProcessingMaxActiveSeconds: 1800},
		Server: ServerConfig{
			ShutdownTimeout: DurationSec(time.Second),
			PublicBaseURL:   "https://hub.example.com",
		},
		Database: DatabaseConfig{
			MaxConns: 2,
			MinConns: 1,
		},
		Webhook: WebhookConfig{
			DeliveryMaxConcurrent: 1,
			DeliveryMaxAttempts:   1,
			MaxFanOutPerEvent:     1,
			MaxCount:              1,
		},
		MessagePublisher: MessagePublisherConfig{
			BufferSize:         1,
			PerEventTimeoutSec: 1,
		},
	}
}

// TestLoad_GoogleCloudFallbackCoversAllEnrichments locks the documented behavior that the
// global GOOGLE_CLOUD_PROJECT/LOCATION pair backs every enrichment type, not just embedding
// (.env.example says "or use GOOGLE_CLOUD_PROJECT" for all four).
func TestLoad_GoogleCloudFallbackCoversAllEnrichments(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "fallback-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "europe-west3")

	for _, prefix := range enrichmentEnvPrefixes {
		unsetEnv(t, prefix+"_GOOGLE_CLOUD_PROJECT", prefix+"_GOOGLE_CLOUD_LOCATION")
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	for name, got := range map[string]struct{ project, location string }{
		"embedding":   {cfg.Embedding.GoogleCloudProject, cfg.Embedding.GoogleCloudLocation},
		"translation": {cfg.Translation.GoogleCloudProject, cfg.Translation.GoogleCloudLocation},
		"sentiment":   {cfg.Sentiment.GoogleCloudProject, cfg.Sentiment.GoogleCloudLocation},
		"emotions":    {cfg.Emotions.GoogleCloudProject, cfg.Emotions.GoogleCloudLocation},
	} {
		if got.project != "fallback-project" || got.location != "europe-west3" {
			t.Errorf("%s GoogleCloud = (%q, %q), want the global fallback pair", name, got.project, got.location)
		}
	}
}

// TestLoad_EnrichmentTunablesCoerced locks the <=0 coercion for every enrichment type: an
// explicit 0 must not fail worker startup (MaxWorkers 0) or fall through to River's default
// of 25 attempts.
func TestLoad_EnrichmentTunablesCoerced(t *testing.T) {
	t.Setenv("API_KEY", "test-api-key")
	t.Setenv("SENTIMENT_MAX_CONCURRENT", "0")
	t.Setenv("SENTIMENT_MAX_ATTEMPTS", "0")
	t.Setenv("EMOTIONS_MAX_CONCURRENT", "-1")
	t.Setenv("EMOTIONS_MAX_ATTEMPTS", "0")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Sentiment.MaxConcurrent != 5 || cfg.Sentiment.MaxAttempts != 3 {
		t.Errorf("Sentiment tunables = (%d, %d), want coerced (5, 3)",
			cfg.Sentiment.MaxConcurrent, cfg.Sentiment.MaxAttempts)
	}

	if cfg.Emotions.MaxConcurrent != 5 || cfg.Emotions.MaxAttempts != 3 {
		t.Errorf("Emotions tunables = (%d, %d), want coerced (5, 3)",
			cfg.Emotions.MaxConcurrent, cfg.Emotions.MaxAttempts)
	}
}

// TestLoad_SentimentEmotionsBaseURLValidated locks the startup URL validation for the two
// newer types: a schemeless base URL must fail fast like embedding/translation, not boot
// cleanly and then fail every job at request time.
func TestLoad_SentimentEmotionsBaseURLValidated(t *testing.T) {
	t.Run("sentiment", func(t *testing.T) {
		t.Setenv("API_KEY", "test-api-key")
		t.Setenv("SENTIMENT_BASE_URL", "llm.internal:4000")

		_, err := Load()
		if !errors.Is(err, ErrInvalidSentimentBaseURL) {
			t.Fatalf("Load() error = %v, want ErrInvalidSentimentBaseURL", err)
		}
	})

	t.Run("emotions", func(t *testing.T) {
		t.Setenv("API_KEY", "test-api-key")
		t.Setenv("EMOTIONS_BASE_URL", "llm.internal:4000")

		_, err := Load()
		if !errors.Is(err, ErrInvalidEmotionsBaseURL) {
			t.Fatalf("Load() error = %v, want ErrInvalidEmotionsBaseURL", err)
		}
	})

	t.Run("valid URLs are normalized and accepted", func(t *testing.T) {
		t.Setenv("API_KEY", "test-api-key")
		t.Setenv("SENTIMENT_BASE_URL", "https://llm.internal:4000/v1/")
		t.Setenv("EMOTIONS_BASE_URL", "https://llm.internal:4000/v1")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Sentiment.BaseURL == "" || cfg.Emotions.BaseURL == "" {
			t.Errorf("base URLs = (%q, %q), want normalized non-empty",
				cfg.Sentiment.BaseURL, cfg.Emotions.BaseURL)
		}
	})
}

// TestLoad_MalformedDotEnvWithholdsContent locks the secret-safety contract: a malformed .env
// must produce a static error, never one embedding the file's content (godotenv parse errors
// echo the remainder of the file — API keys included — and main logs the error).
func TestLoad_MalformedDotEnvWithholdsContent(t *testing.T) {
	dir := t.TempDir()

	secret := "sk-super-secret-value"
	// An unterminated quote makes godotenv's parser fail while the secret is still unread.
	if err := os.WriteFile(dir+"/.env", []byte("BROKEN=\"unterminated\nSENTIMENT_PROVIDER_API_KEY="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)
	t.Setenv("API_KEY", "test-api-key")

	_, err := Load()
	if !errors.Is(err, ErrDotEnvMalformed) {
		t.Fatalf("Load() error = %v, want ErrDotEnvMalformed", err)
	}

	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "unterminated") {
		t.Fatalf("Load() error leaks .env content: %q", err.Error())
	}
}

// TestLoad_SurfacesEnvCoercionError is the counterpart to the secret-safety test: a struct-
// coercion failure (a non-numeric int env var) carries no .env file content, so it must be
// surfaced with the offending variable named — not masked as the misleading ErrDotEnvMalformed.
func TestLoad_SurfacesEnvCoercionError(t *testing.T) {
	t.Setenv("SENTIMENT_MAX_ATTEMPTS", "not-a-number")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() error = nil, want a coercion error for SENTIMENT_MAX_ATTEMPTS")
	}

	if errors.Is(err, ErrDotEnvMalformed) {
		t.Fatalf("Load() masked a struct-coercion error as ErrDotEnvMalformed; it carries no file content and must be surfaced: %v", err)
	}

	if !strings.Contains(err.Error(), "SENTIMENT_MAX_ATTEMPTS") {
		t.Fatalf("Load() error = %v, want it to name the offending SENTIMENT_MAX_ATTEMPTS variable", err)
	}
}

func TestCIDRSetSetValue(t *testing.T) {
	var set CIDRSet

	if err := set.SetValue("100.64.0.0/10, 64:ff9b::/96 ,"); err != nil {
		t.Fatalf("SetValue() error = %v, want nil", err)
	}

	if len(set) != 2 {
		t.Fatalf("len(set) = %d, want 2 (blank entries skipped)", len(set))
	}

	if got := set[0].String(); got != "100.64.0.0/10" {
		t.Errorf("set[0] = %q, want %q", got, "100.64.0.0/10")
	}

	if !set[0].Contains(netip.MustParseAddr("100.100.100.100")) {
		t.Error("parsed prefix does not contain an address inside its range")
	}

	var empty CIDRSet
	if err := empty.SetValue(""); err != nil {
		t.Fatalf("SetValue(\"\") error = %v, want nil", err)
	}

	if len(empty) != 0 {
		t.Errorf("len(empty) = %d, want 0", len(empty))
	}
}

// A typo in an SSRF allowlist must fail startup rather than being silently skipped: skipping it
// would leave the operator believing a range is permitted when it is not, and a mistyped prefix
// could name a wider range than intended.
func TestCIDRSetSetValue_RejectsMalformedEntry(t *testing.T) {
	for _, raw := range []string{"not-a-cidr", "100.64.0.0", "100.64.0.0/99", "100.64.0.0/10,garbage"} {
		var set CIDRSet
		if err := set.SetValue(raw); err == nil {
			t.Errorf("SetValue(%q) error = nil, want error", raw)
		}
	}
}

// A host address (e.g. 100.64.0.1/10) is normalized to its network so Contains behaves as the
// operator expects rather than depending on which host they happened to type.
func TestCIDRSetSetValue_MasksHostBits(t *testing.T) {
	var set CIDRSet
	if err := set.SetValue("100.64.0.5/10"); err != nil {
		t.Fatalf("SetValue() error = %v, want nil", err)
	}

	if got := set[0].String(); got != "100.64.0.0/10" {
		t.Errorf("set[0] = %q, want %q", got, "100.64.0.0/10")
	}
}

func TestLoad_WebhookAllowedCIDRs(t *testing.T) {
	t.Run("empty when unset", func(t *testing.T) {
		unsetEnv(t, "WEBHOOK_ALLOWED_CIDRS")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if len(cfg.Webhook.AllowedCIDRs) != 0 {
			t.Errorf("Webhook.AllowedCIDRs = %v, want empty by default", cfg.Webhook.AllowedCIDRs)
		}
	})

	t.Run("parsed from WEBHOOK_ALLOWED_CIDRS", func(t *testing.T) {
		t.Setenv("WEBHOOK_ALLOWED_CIDRS", "100.64.0.0/10,64:ff9b::/96")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if len(cfg.Webhook.AllowedCIDRs) != 2 {
			t.Fatalf("len(Webhook.AllowedCIDRs) = %d, want 2", len(cfg.Webhook.AllowedCIDRs))
		}

		if !cfg.Webhook.AllowedCIDRs[0].Contains(netip.MustParseAddr("100.64.0.1")) {
			t.Error("configured tailnet prefix does not contain 100.64.0.1")
		}
	})

	// Fail closed: a malformed allowlist must stop the process, not start it with a policy the
	// operator did not write.
	t.Run("malformed value fails startup", func(t *testing.T) {
		t.Setenv("WEBHOOK_ALLOWED_CIDRS", "100.64.0.0/10,not-a-cidr")

		if _, err := Load(); err == nil {
			t.Fatal("Load() error = nil, want error for a malformed WEBHOOK_ALLOWED_CIDRS")
		}
	})
}

// TestLoad_TestsIgnoreAmbientEnv replays the tests that assert a default or a fallback with every
// variable they depend on set in the environment, as `make tests` and `make check-coverage` do
// when they source a developer's .env (ENG-2277). Each replayed test must clear what it asserts
// is unset rather than inherit it.
func TestLoad_TestsIgnoreAmbientEnv(t *testing.T) {
	ambient := map[string]string{
		"SENTIMENT_MODEL":                   "ambient-model",
		"WEBHOOK_DELIVERY_MAX_ATTEMPTS":     "7",
		"WEBHOOK_ALLOWED_CIDRS":             "10.0.0.0/8",
		"TENANT_SETTINGS_CACHE_SIZE":        "7",
		"TENANT_PURGE_LOCK_TIMEOUT_SECONDS": "7",
	}
	for _, prefix := range enrichmentEnvPrefixes {
		ambient[prefix+"_GOOGLE_CLOUD_PROJECT"] = "ambient-project"
		ambient[prefix+"_GOOGLE_CLOUD_LOCATION"] = "ambient-location"
	}

	for key, value := range ambient {
		t.Setenv(key, value)
	}

	for name, test := range map[string]func(*testing.T){
		"Sentiment":                               TestLoad_Sentiment,
		"WebhookDeliveryMaxAttempts":              TestLoad_WebhookDeliveryMaxAttempts,
		"WebhookAllowedCIDRs":                     TestLoad_WebhookAllowedCIDRs,
		"TenantSettingsCacheSize":                 TestLoad_TenantSettingsCacheSize,
		"TenantDataPurgeLockTimeout":              TestLoad_TenantDataPurgeLockTimeout,
		"EmbeddingGoogleCloudProjectFallback":     TestLoad_EmbeddingGoogleCloudProject_fallback,
		"EmbeddingGoogleCloudLocationFallback":    TestLoad_EmbeddingGoogleCloudLocation_fallback,
		"GoogleCloudFallbackCoversAllEnrichments": TestLoad_GoogleCloudFallbackCoversAllEnrichments,
	} {
		t.Run(name, test)
	}
}
