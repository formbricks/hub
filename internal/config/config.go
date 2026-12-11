// Package config provides application configuration loaded from environment variables
// and optional .env file via cleanenv.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ilyakaznacheev/cleanenv"
	"github.com/joho/godotenv"
	"golang.org/x/text/language"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/pkg/database"
)

// Sentinel errors for configuration validation (err113).
var (
	ErrTaxonomyProcessingBudget        = errors.New("taxonomy processing windows require 1..100000 batches and 1..86400 active seconds")
	ErrWebhookDeliveryMaxConcurrent    = errors.New("WEBHOOK_DELIVERY_MAX_CONCURRENT must be a positive integer")
	ErrWebhookDeliveryMaxAttempts      = errors.New("WEBHOOK_DELIVERY_MAX_ATTEMPTS must be a positive integer")
	ErrWebhookMaxFanOutPerEvent        = errors.New("WEBHOOK_MAX_FAN_OUT_PER_EVENT must be a positive integer")
	ErrMessagePublisherQueueMaxSize    = errors.New("MESSAGE_PUBLISHER_QUEUE_MAX_SIZE must be a positive integer")
	ErrMessagePublisherPerEventTimeout = errors.New("MESSAGE_PUBLISHER_PER_EVENT_TIMEOUT_SECONDS must be a positive integer")
	ErrShutdownTimeoutSeconds          = errors.New("SHUTDOWN_TIMEOUT_SECONDS must be a positive integer")
	ErrWebhookMaxCount                 = errors.New("WEBHOOK_MAX_COUNT must be a positive integer")
	ErrDatabaseMinConnsExceedsMax      = errors.New("DATABASE_MIN_CONNS must not exceed DATABASE_MAX_CONNS")
	ErrInvalidPublicBaseURL            = errors.New("PUBLIC_BASE_URL must be an absolute http(s) URL without query or fragment")
	ErrInvalidEmbeddingBaseURL         = errors.New("EMBEDDING_BASE_URL must be an absolute http(s) URL without query or fragment")
	ErrInvalidTranslationBaseURL       = errors.New("TRANSLATION_BASE_URL must be an absolute http(s) URL without query or fragment")
	ErrInvalidSentimentBaseURL         = errors.New("SENTIMENT_BASE_URL must be an absolute http(s) URL without query or fragment")
	ErrInvalidEmotionsBaseURL          = errors.New("EMOTIONS_BASE_URL must be an absolute http(s) URL without query or fragment")
	// ErrDotEnvMalformed deliberately withholds the parser's own message: godotenv error strings
	// echo raw file content (up to the whole remainder of the file), which for a .env means
	// secrets — API keys, the database password — straight into startup logs.
	ErrDotEnvMalformed = errors.New(
		".env file is malformed (fix quoting/characters; parse detail withheld to avoid logging secrets)")
	ErrInvalidTranslationDefaultLanguage = errors.New("TRANSLATION_DEFAULT_LANGUAGE must be a valid BCP-47 locale (e.g. en-US)")
	ErrInvalidTaxonomyServiceURL         = errors.New("TAXONOMY_SERVICE_URL must be an absolute http(s) URL without query or fragment")
	// ErrTaxonomyEmbeddingModelCollision: the two embeddings are stored per model, and their vectors
	// are built from different input (the taxonomy one prefers the translation). One model key for
	// both would make each overwrite the other's vector and mark it stale, re-embedding forever.
	ErrTaxonomyEmbeddingModelCollision = errors.New("TAXONOMY_EMBEDDING_MODEL must differ from EMBEDDING_MODEL")
	// ErrInvalidEmbeddingMaxInputBytes and its three siblings exist one per enrichment so the message
	// names the env var the operator actually set, the way every other per-type error in this block
	// does. The floor is one rune (4 bytes, the longest UTF-8 encoding): below it, a record that
	// starts with a longer rune is cut to nothing, handing an enrichment empty text for a record
	// that has some.
	ErrInvalidEmbeddingMaxInputBytes = errors.New(
		"EMBEDDING_MAX_INPUT_BYTES must be 0 (unlimited) or at least 4 bytes (one rune)")
	ErrInvalidTranslationMaxInputBytes = errors.New(
		"TRANSLATION_MAX_INPUT_BYTES must be 0 (unlimited) or at least 4 bytes (one rune)")
	ErrInvalidSentimentMaxInputBytes = errors.New(
		"SENTIMENT_MAX_INPUT_BYTES must be 0 (unlimited) or at least 4 bytes (one rune)")
	ErrInvalidEmotionsMaxInputBytes = errors.New(
		"EMOTIONS_MAX_INPUT_BYTES must be 0 (unlimited) or at least 4 bytes (one rune)")
)

// DefaultDatabaseURL is the default connection URL when DATABASE_URL is unset (local/test only).
// Runtime binaries (hub-worker, backfill-embeddings) should reject this and require an explicit URL.
//
//nolint:gosec // test default URL, not a production secret
const DefaultDatabaseURL = "postgres://postgres:postgres@localhost:5432/test_db?sslmode=disable"

const (
	defaultEmbeddingJobTimeout          = 60 * time.Second
	defaultEmbeddingPreflightTimeout    = 10 * time.Second
	defaultEmbeddingPreflightInterval   = 60 * time.Second
	defaultEmbeddingPreflightSuccessTTL = 120 * time.Second
	defaultEmbeddingPreflightSnooze     = 30 * time.Second
	defaultEmbeddingReconcileInterval   = 5 * time.Minute
	defaultEmbeddingReconcileRetryAfter = 15 * time.Minute
)

// Default input caps for the enrichment pipelines, in UTF-8 bytes (see service.TextCap for why
// bytes rather than runes or tokens).
//
// Embedding is the tight one because it is the only pipeline with a HARD limit: an embedding model
// refuses an over-long input outright, which after ENG-2375 is a terminal failure — the record never
// gets a vector and never becomes searchable. 12,000 bytes is ~8,000 tokens at the worst bytes-per-
// token ratio any script shows (Korean and emoji run about 1.5), so it fits the 8,192-token window
// of both text-embedding-3-* and the gte-multilingual-base runtime the chart ships, while still
// embedding 12,000 characters of Latin text. A deployment on a 2,048-token embedding model wants
// roughly 3,000.
//
// The classify caps are cost bounds, not limits: every chat model in use accepts the full 30,000-
// rune ingest cap. 24,000 bytes is ~6,000 Latin tokens and ~16,000 tokens at worst — a bound that
// keeps the per-record, per-edit, per-pipeline spend predictable without trimming text a classifier
// would have used. Raise it for long-form translation, lower it to bound an open-ingest deployment.
// Translation is the one that SKIPS rather than trims past its cap, because half a translation
// stored as complete is wrong.
const (
	defaultEmbeddingMaxInputBytes = 12000
	defaultClassifyMaxInputBytes  = 24000
)

// Config holds all application configuration in nested groups.
type Config struct {
	Server              ServerConfig
	Database            DatabaseConfig
	River               RiverConfig
	Webhook             WebhookConfig
	MessagePublisher    MessagePublisherConfig
	Embedding           EmbeddingConfig
	EnrichmentReconcile EnrichmentReconcileConfig
	Translation         TranslationConfig
	Sentiment           SentimentConfig
	Emotions            EmotionsConfig
	TenantSettingsCache TenantSettingsCacheConfig
	Taxonomy            TaxonomyConfig
	TenantData          TenantDataConfig
	Observability       ObservabilityConfig
}

// ServerConfig holds HTTP server and process settings.
type ServerConfig struct {
	Port            string      `env:"PORT"                     env-default:"8080"`
	HubAPIKey       string      `env:"API_KEY"`
	PublicBaseURL   string      `env:"PUBLIC_BASE_URL"`
	LogLevel        string      `env:"LOG_LEVEL"                env-default:"info"`
	LogFormat       string      `env:"LOG_FORMAT"               env-default:"text"`
	ShutdownTimeout DurationSec `env:"SHUTDOWN_TIMEOUT_SECONDS" env-default:"30"`
}

// DatabaseConfig holds database connection settings.
type DatabaseConfig struct {
	URL               string      `env:"DATABASE_URL"                         env-default:"postgres://postgres:postgres@localhost:5432/test_db?sslmode=disable"` //nolint:lll // default connection URL
	MaxConns          int         `env:"DATABASE_MAX_CONNS"                   env-default:"25"`
	MinConns          int         `env:"DATABASE_MIN_CONNS"                   env-default:"0"`
	MaxConnLifetime   DurationSec `env:"DATABASE_MAX_CONN_LIFETIME_SECONDS"   env-default:"3600"`
	MaxConnIdleTime   DurationSec `env:"DATABASE_MAX_CONN_IDLE_TIME_SECONDS"  env-default:"1800"`
	HealthCheckPeriod DurationSec `env:"DATABASE_HEALTH_CHECK_PERIOD_SECONDS" env-default:"60"`
	ConnectTimeout    DurationSec `env:"DATABASE_CONNECT_TIMEOUT_SECONDS"     env-default:"10"`
}

// PoolConfig returns database pool options for this config (for use with database.NewPostgresPool).
func (d *DatabaseConfig) PoolConfig() database.PoolConfig {
	return database.PoolConfig{
		MaxConns:          d.MaxConns,
		MinConns:          d.MinConns,
		MaxConnLifetime:   d.MaxConnLifetime.Duration(),
		MaxConnIdleTime:   d.MaxConnIdleTime.Duration(),
		HealthCheckPeriod: d.HealthCheckPeriod.Duration(),
		ConnectTimeout:    d.ConnectTimeout.Duration(),
	}
}

// RiverConfig holds River client settings (worker process). Zero values mean use River defaults.
// See https://pkg.go.dev/github.com/riverqueue/river#Config.
type RiverConfig struct {
	// JobTimeoutSec is the max time a job may run before its context is cancelled. 0 = River default (1m).
	JobTimeoutSec DurationSec `env:"RIVER_JOB_TIMEOUT_SECONDS" env-default:"0"`
	// RescueStuckJobsAfterSec: how long a "running" job is considered stuck (then retried/discarded). 0 = River default.
	RescueStuckJobsAfterSec DurationSec `env:"RIVER_RESCUE_STUCK_JOBS_AFTER_SECONDS" env-default:"0"`
	// CompletedJobRetentionSec is how long to keep completed jobs before cleanup. -1 = disable deletion.
	CompletedJobRetentionSec int `env:"RIVER_COMPLETED_JOB_RETENTION_SECONDS" env-default:"86400"`
	// ClientID identifies this client instance (logs, leader election). Empty = auto-generated.
	ClientID string `env:"RIVER_CLIENT_ID" env-default:""`
}

// WebhookConfig holds webhook delivery and enqueue settings.
type WebhookConfig struct {
	DeliveryMaxConcurrent   int          `env:"WEBHOOK_DELIVERY_MAX_CONCURRENT"    env-default:"100"`
	DeliveryMaxAttempts     int          `env:"WEBHOOK_DELIVERY_MAX_ATTEMPTS"      env-default:"3"`
	MaxFanOutPerEvent       int          `env:"WEBHOOK_MAX_FAN_OUT_PER_EVENT"      env-default:"500"`
	MaxCount                int          `env:"WEBHOOK_MAX_COUNT"                  env-default:"500"`
	HTTPTimeout             DurationSec  `env:"WEBHOOK_HTTP_TIMEOUT_SECONDS"       env-default:"15"`
	EnqueueMaxRetries       int          `env:"WEBHOOK_ENQUEUE_MAX_RETRIES"        env-default:"3"`
	EnqueueInitialBackoffMs int          `env:"WEBHOOK_ENQUEUE_INITIAL_BACKOFF_MS" env-default:"100"`
	EnqueueMaxBackoffMs     int          `env:"WEBHOOK_ENQUEUE_MAX_BACKOFF_MS"     env-default:"2000"`
	URLBlacklist            BlacklistSet `env:"WEBHOOK_BLACKLIST"                  env-default:"localhost,127.0.0.1,::1,169.254.169.254"`
	AllowedCIDRs            CIDRSet      `env:"WEBHOOK_ALLOWED_CIDRS"`
}

// MessagePublisherConfig holds event channel and timeout settings.
type MessagePublisherConfig struct {
	BufferSize         int `env:"MESSAGE_PUBLISHER_QUEUE_MAX_SIZE"            env-default:"16384"`
	PerEventTimeoutSec int `env:"MESSAGE_PUBLISHER_PER_EVENT_TIMEOUT_SECONDS" env-default:"10"`
}

// EmbeddingConfig holds embedding provider and queue settings.
type EmbeddingConfig struct {
	ProviderAPIKey      string      `env:"EMBEDDING_PROVIDER_API_KEY"`
	Provider            string      `env:"EMBEDDING_PROVIDER"`
	Model               string      `env:"EMBEDDING_MODEL"`
	ResponseModel       string      `env:"EMBEDDING_RESPONSE_MODEL"`
	BaseURL             string      `env:"EMBEDDING_BASE_URL"`
	MaxConcurrent       int         `env:"EMBEDDING_MAX_CONCURRENT"                env-default:"5"`
	MaxAttempts         int         `env:"EMBEDDING_MAX_ATTEMPTS"                  env-default:"5"`
	JobTimeout          DurationSec `env:"EMBEDDING_JOB_TIMEOUT_SECONDS"           env-default:"60"`
	PreflightTimeout    DurationSec `env:"EMBEDDING_PREFLIGHT_TIMEOUT_SECONDS"     env-default:"10"`
	PreflightInterval   DurationSec `env:"EMBEDDING_PREFLIGHT_INTERVAL_SECONDS"    env-default:"60"`
	PreflightSuccessTTL DurationSec `env:"EMBEDDING_PREFLIGHT_SUCCESS_TTL_SECONDS" env-default:"120"`
	PreflightSnooze     DurationSec `env:"EMBEDDING_PREFLIGHT_SNOOZE_SECONDS"      env-default:"30"`
	// MaxInputBytes caps the text sent to the embedding provider, in UTF-8 bytes; 0 disables the
	// cap. Over the cap the input is trimmed to its first N bytes, because a vector for the first
	// part of a record beats no vector at all — an over-long input is a terminal provider failure,
	// which leaves the record permanently unsearchable (ENG-3908).
	MaxInputBytes          int         `env:"EMBEDDING_MAX_INPUT_BYTES"               env-default:"12000"`
	BatchSize              int         `env:"EMBEDDING_BATCH_SIZE"                    env-default:"1"`
	BatchMaxWaitMs         int         `env:"EMBEDDING_BATCH_MAX_WAIT_MS"             env-default:"25"`
	BatchMaxInFlight       int         `env:"EMBEDDING_BATCH_MAX_IN_FLIGHT"           env-default:"1"`
	ReconcileEnabled       bool        `env:"EMBEDDING_RECONCILE_ENABLED"`
	ReconcileInterval      DurationSec `env:"EMBEDDING_RECONCILE_INTERVAL_SECONDS"    env-default:"300"`
	ReconcileRetryAfter    DurationSec `env:"EMBEDDING_RECONCILE_RETRY_AFTER_SECONDS" env-default:"900"`
	ReconcileTargetDepth   int         `env:"EMBEDDING_RECONCILE_TARGET_DEPTH"        env-default:"100"`
	ReconcileMaxConcurrent int         `env:"EMBEDDING_RECONCILE_MAX_CONCURRENT"      env-default:"1"`
	HTTPDisableKeepAlives  bool        `env:"EMBEDDING_HTTP_DISABLE_KEEP_ALIVES"      env-default:"false"`
	Normalize              bool        `env:"EMBEDDING_NORMALIZE"                     env-default:"false"`
	GoogleCloudProject     string      `env:"EMBEDDING_GOOGLE_CLOUD_PROJECT"`
	GoogleCloudLocation    string      `env:"EMBEDDING_GOOGLE_CLOUD_LOCATION"`
}

// TranslationConfig holds the feedback open-text translation enrichment settings
// (ENG-1255). Translation is disabled unless Provider and Model are both set.
type TranslationConfig struct {
	ProviderAPIKey string `env:"TRANSLATION_PROVIDER_API_KEY"`
	Provider       string `env:"TRANSLATION_PROVIDER"`
	Model          string `env:"TRANSLATION_MODEL"`
	BaseURL        string `env:"TRANSLATION_BASE_URL"`
	// DefaultLanguage is the fallback target language (BCP-47) applied when a tenant has no
	// target_language of its own. Empty means no fallback — translation is then per-tenant
	// opt-in (a tenant is translated only once it sets its own target). Normalized to
	// canonical form at load.
	DefaultLanguage string `env:"TRANSLATION_DEFAULT_LANGUAGE"`
	MaxConcurrent   int    `env:"TRANSLATION_MAX_CONCURRENT"   env-default:"5"`
	MaxAttempts     int    `env:"TRANSLATION_MAX_ATTEMPTS"     env-default:"3"`
	// MaxInputBytes caps the text sent to the translation provider, in UTF-8 bytes; 0 disables the
	// cap. Over the cap the record is SKIPPED and marked failed_terminal rather than trimmed: a
	// translation of the first N bytes of an answer is wrong stored as if it were the whole thing.
	// The refusal happens before any provider call, so retrying one costs nothing — but note that
	// raising this value later does not clear markers already written, so records refused under the
	// old value stay terminally failed until their tenant clears them (ENG-3908).
	MaxInputBytes          int    `env:"TRANSLATION_MAX_INPUT_BYTES"          env-default:"24000"`
	ReconcileMaxConcurrent int    `env:"TRANSLATION_RECONCILE_MAX_CONCURRENT" env-default:"2"`
	GoogleCloudProject     string `env:"TRANSLATION_GOOGLE_CLOUD_PROJECT"`
	GoogleCloudLocation    string `env:"TRANSLATION_GOOGLE_CLOUD_LOCATION"`
}

// SentimentConfig holds the feedback sentiment-enrichment provider settings (ENG-1529).
// Sentiment enrichment is disabled unless Provider and Model are both set — the same
// provider+model gate embeddings and translation use (there is no separate enable flag).
type SentimentConfig struct {
	ProviderAPIKey string `env:"SENTIMENT_PROVIDER_API_KEY"`
	Provider       string `env:"SENTIMENT_PROVIDER"`
	Model          string `env:"SENTIMENT_MODEL"`
	BaseURL        string `env:"SENTIMENT_BASE_URL"`
	MaxConcurrent  int    `env:"SENTIMENT_MAX_CONCURRENT"   env-default:"5"`
	MaxAttempts    int    `env:"SENTIMENT_MAX_ATTEMPTS"     env-default:"3"`
	// MaxInputBytes caps the text sent to the sentiment provider, in UTF-8 bytes; 0 disables the
	// cap. Over the cap the input is trimmed: the polarity of the first N bytes of an answer is
	// still a useful label, and classifying nothing is not (ENG-3908).
	MaxInputBytes          int    `env:"SENTIMENT_MAX_INPUT_BYTES"          env-default:"24000"`
	ReconcileMaxConcurrent int    `env:"SENTIMENT_RECONCILE_MAX_CONCURRENT" env-default:"2"`
	GoogleCloudProject     string `env:"SENTIMENT_GOOGLE_CLOUD_PROJECT"`
	GoogleCloudLocation    string `env:"SENTIMENT_GOOGLE_CLOUD_LOCATION"`
}

// Enabled reports whether translation enrichment is configured (provider and model both set).
// The single definition of "translation is configured": the API's status and retry gates and the
// worker's client and sweep gates all call this, so the policy cannot diverge between processes.
func (c TranslationConfig) Enabled() bool {
	return c.Provider != "" && c.Model != ""
}

// Enabled reports whether sentiment enrichment is configured (provider and model both set).
func (c SentimentConfig) Enabled() bool {
	return c.Provider != "" && c.Model != ""
}

// EmotionsConfig holds the feedback emotion-enrichment provider settings (ENG-1573).
// Emotion enrichment is disabled unless Provider and Model are both set — the same
// provider+model gate the other enrichments use (there is no separate enable flag).
type EmotionsConfig struct {
	ProviderAPIKey string `env:"EMOTIONS_PROVIDER_API_KEY"`
	Provider       string `env:"EMOTIONS_PROVIDER"`
	Model          string `env:"EMOTIONS_MODEL"`
	BaseURL        string `env:"EMOTIONS_BASE_URL"`
	MaxConcurrent  int    `env:"EMOTIONS_MAX_CONCURRENT"   env-default:"5"`
	MaxAttempts    int    `env:"EMOTIONS_MAX_ATTEMPTS"     env-default:"3"`
	// MaxInputBytes caps the text sent to the emotions provider, in UTF-8 bytes; 0 disables the cap.
	// Over the cap the input is trimmed, like sentiment (ENG-3908).
	MaxInputBytes          int    `env:"EMOTIONS_MAX_INPUT_BYTES"          env-default:"24000"`
	ReconcileMaxConcurrent int    `env:"EMOTIONS_RECONCILE_MAX_CONCURRENT" env-default:"2"`
	GoogleCloudProject     string `env:"EMOTIONS_GOOGLE_CLOUD_PROJECT"`
	GoogleCloudLocation    string `env:"EMOTIONS_GOOGLE_CLOUD_LOCATION"`
}

// Enabled reports whether emotion enrichment is configured (provider and model both set).
func (c EmotionsConfig) Enabled() bool {
	return c.Provider != "" && c.Model != ""
}

// TenantSettingsCacheConfig configures the per-process tenant-settings cache that
// the translation enqueue gate and worker use to resolve a tenant's target
// language without hitting the database on every feedback event. A short TTL
// bounds cross-replica staleness; the worker records the target it actually used,
// so a changed target self-corrects on the next write.
type TenantSettingsCacheConfig struct {
	Size int         `env:"TENANT_SETTINGS_CACHE_SIZE"        env-default:"2048"`
	TTL  DurationSec `env:"TENANT_SETTINGS_CACHE_TTL_SECONDS" env-default:"60"`
}

// TaxonomyConfig holds Hub-to-taxonomy service settings.
type TaxonomyConfig struct {
	OrganizationPolicyURL      string `env:"TAXONOMY_ORGANIZATION_POLICY_URL"`
	OrganizationPolicyToken    string `env:"TAXONOMY_ORGANIZATION_POLICY_TOKEN"`
	ProcessingMaxBatches       int64  `env:"TAXONOMY_PROCESSING_MAX_BATCHES"        env-default:"1000"`
	ProcessingMaxActiveSeconds int64  `env:"TAXONOMY_PROCESSING_MAX_ACTIVE_SECONDS" env-default:"1800"`
	ClassificationConcurrency  int    `env:"TAXONOMY_CLASSIFICATION_CONCURRENCY"    env-default:"4"`
	ServiceURL                 string `env:"TAXONOMY_SERVICE_URL"`
	ServiceToken               string `env:"TAXONOMY_SERVICE_TOKEN"`
	HubInternalAPIToken        string `env:"HUB_INTERNAL_API_TOKEN"`
	EmbeddingModel             string `env:"TAXONOMY_EMBEDDING_MODEL"`
	MinimumEmbeddedRecords     int    `env:"TAXONOMY_MIN_EMBEDDED_RECORDS"          env-default:"20"`
	// StuckRunTimeout is the maximum time a pending/running run may go without its updated_at being
	// bumped (via the internal heartbeat endpoint) before the reaper force-fails it. Keep the default
	// compatible with taxonomy images that do not heartbeat through terminal callbacks; operators may
	// lower it after deploying a heartbeat-capable image and retaining several heartbeat intervals of
	// headroom.
	StuckRunTimeout DurationSec `env:"TAXONOMY_STUCK_RUN_TIMEOUT_SECONDS" env-default:"1800"`
	// ReaperInterval is how often the reaper sweeps for stuck runs.
	ReaperInterval DurationSec `env:"TAXONOMY_REAPER_INTERVAL_SECONDS" env-default:"60"`
}

// ProcessingLimits supplies the same trusted policy to API admission and worker admission.
func (cfg TaxonomyConfig) ProcessingLimits() models.TaxonomyProcessingLimits {
	return models.TaxonomyProcessingLimits{
		MaxComputeBatches:       cfg.ProcessingMaxBatches,
		MaxActiveComputeSeconds: cfg.ProcessingMaxActiveSeconds,
	}
}

// TenantDataConfig holds tenant data purge settings.
type TenantDataConfig struct {
	// PurgeLockTimeout bounds how long a tenant data purge waits for in-flight
	// tenant-owned writes to drain before giving up with a retryable conflict.
	// Must be positive: 0 would mean "wait forever" at the database level.
	PurgeLockTimeout DurationSec `env:"TENANT_PURGE_LOCK_TIMEOUT_SECONDS" env-default:"5"`
}

// ObservabilityConfig holds OpenTelemetry settings.
type ObservabilityConfig struct {
	MetricsExporter string `env:"OTEL_METRICS_EXPORTER"`
	TracesExporter  string `env:"OTEL_TRACES_EXPORTER"`
}

// DurationSec parses integer seconds from env and stores as time.Duration.
// It implements cleanenv.Setter for use in config structs.
type DurationSec time.Duration

// SetValue implements cleanenv.Setter. s is the raw env value (e.g. "30" for seconds).
func (d *DurationSec) SetValue(s string) error {
	if s == "" {
		return nil
	}

	sec, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return fmt.Errorf("parse duration seconds: %w", err)
	}

	*d = DurationSec(time.Duration(sec) * time.Second)

	return nil
}

// Duration returns the value as time.Duration.
func (d *DurationSec) Duration() time.Duration {
	return time.Duration(*d)
}

// CIDRSet is a list of CIDR ranges that re-permit otherwise-blocked private/reserved webhook
// targets (e.g. a tailnet in 100.64.0.0/10). It implements cleanenv.Setter by parsing a
// comma-separated list of prefixes.
type CIDRSet []netip.Prefix

// SetValue implements cleanenv.Setter.
//
// Unlike parseBlacklist, an unparseable entry is a hard error rather than a skipped one: this list
// widens what the SSRF classifier permits, so a typo must fail startup instead of silently leaving
// a range blocked (or, worse, being read as a different range than intended).
func (c *CIDRSet) SetValue(s string) error {
	out, err := parseCIDRSet(s)
	if err != nil {
		return err
	}

	*c = out

	return nil
}

func parseCIDRSet(s string) (CIDRSet, error) {
	var out CIDRSet

	for part := range strings.SplitSeq(s, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}

		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return nil, fmt.Errorf("parse webhook allowed CIDR %q: %w", entry, err)
		}

		out = append(out, prefix.Masked())
	}

	return out, nil
}

// BlacklistSet is a set of normalized hostnames (e.g. for SSRF mitigation).
// It implements cleanenv.Setter by parsing a comma-separated list.
type BlacklistSet map[string]struct{}

// SetValue implements cleanenv.Setter.
func (b *BlacklistSet) SetValue(s string) error {
	*b = parseBlacklist(s)

	return nil
}

func parseBlacklist(s string) map[string]struct{} {
	out := make(map[string]struct{})

	parts := strings.SplitSeq(s, ",")
	for part := range parts {
		h := strings.TrimSpace(strings.ToLower(part))

		h = strings.TrimSuffix(h, ".")
		if h != "" {
			out[h] = struct{}{}
		}
	}

	return out
}

// Load reads configuration from .env (if present) and environment variables.
// cleanenv supports .env in ReadConfig (see https://github.com/ilyakaznacheev/cleanenv).
// If .env is missing, ReadEnv is used so config comes from the process environment only.
// API_KEY is not required by Load (worker can run without it); validate in API main if needed.
func Load() (*Config, error) {
	cfg := &Config{}

	// cleanenv.ReadConfig(".env", cfg) is split here into its two phases on purpose, to
	// discriminate the error SOURCE:
	//   - A .env *parse* failure (godotenv) is formatted with the offending file content (e.g.
	//     `unexpected character %q in variable name near %q`, the second value being the rest of
	//     the file), and main logs the returned error — surfacing it would put API keys and the
	//     database password into stdout and the log aggregator. It is masked as the static
	//     ErrDotEnvMalformed.
	//   - A struct *coercion* failure from ReadEnv (e.g. a non-numeric SENTIMENT_MAX_ATTEMPTS)
	//     names only the field and env var plus the type error; it carries no file content, so it
	//     is surfaced to point the operator at the actual problem instead of a misleading
	//     "malformed .env".
	// godotenv.Overload mirrors cleanenv's .env handling (parse + unconditional os.Setenv), so a
	// value in .env still overrides a pre-existing environment variable, and a missing file is a
	// no-op (env-only configuration).
	if err := godotenv.Overload(".env"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, ErrDotEnvMalformed
	}

	if err := cleanenv.ReadEnv(cfg); err != nil {
		return nil, fmt.Errorf("read env: %w", err)
	}

	applyDefaults(cfg)

	if err := validate(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

// applyDefaults fills in default values for empty fields (cleanenv may leave nested struct defaults unset).
func applyDefaults(cfg *Config) {
	if cfg.Server.Port == "" {
		cfg.Server.Port = "8080"
	}

	if cfg.Server.LogLevel == "" {
		cfg.Server.LogLevel = "info"
	}

	if cfg.Server.LogFormat == "" {
		cfg.Server.LogFormat = "text"
	}

	const defaultShutdownSec = 30
	if cfg.Server.ShutdownTimeout.Duration() == 0 {
		cfg.Server.ShutdownTimeout = DurationSec(time.Duration(defaultShutdownSec) * time.Second)
	}

	if cfg.Database.URL == "" {
		cfg.Database.URL = DefaultDatabaseURL
	}

	if cfg.Database.MaxConns <= 0 {
		cfg.Database.MaxConns = 25
	}

	if len(cfg.Webhook.URLBlacklist) == 0 {
		cfg.Webhook.URLBlacklist = BlacklistSet(parseBlacklist("localhost,127.0.0.1,::1,169.254.169.254"))
	}

	const defaultWebhookHTTPTimeoutSec = 15
	if cfg.Webhook.HTTPTimeout.Duration() <= 0 {
		cfg.Webhook.HTTPTimeout = DurationSec(time.Duration(defaultWebhookHTTPTimeoutSec) * time.Second)
	}

	if cfg.Webhook.EnqueueMaxRetries < 0 {
		cfg.Webhook.EnqueueMaxRetries = 3
	}

	if cfg.Webhook.EnqueueInitialBackoffMs <= 0 {
		cfg.Webhook.EnqueueInitialBackoffMs = 100
	}

	if cfg.Webhook.EnqueueMaxBackoffMs <= 0 {
		cfg.Webhook.EnqueueMaxBackoffMs = 2000
	}

	// Google Cloud fallbacks: EMBEDDING_* can fall back to GOOGLE_CLOUD_*
	// The global GOOGLE_CLOUD_PROJECT/LOCATION pair backs every enrichment's per-type override
	// (as .env.example documents): one gcloud project setting serves all four pipelines unless a
	// type overrides it.
	for _, pair := range []struct{ project, location *string }{
		{&cfg.Embedding.GoogleCloudProject, &cfg.Embedding.GoogleCloudLocation},
		{&cfg.Translation.GoogleCloudProject, &cfg.Translation.GoogleCloudLocation},
		{&cfg.Sentiment.GoogleCloudProject, &cfg.Sentiment.GoogleCloudLocation},
		{&cfg.Emotions.GoogleCloudProject, &cfg.Emotions.GoogleCloudLocation},
	} {
		if *pair.project == "" {
			*pair.project = os.Getenv("GOOGLE_CLOUD_PROJECT")
		}

		if *pair.location == "" {
			*pair.location = os.Getenv("GOOGLE_CLOUD_LOCATION")
		}
	}

	// Coerce unset/nonsensical worker tunables back to their defaults for every enrichment
	// type. An explicit 0 would otherwise fail hub-worker startup (river rejects MaxWorkers 0)
	// or, worse, flow into InsertOpts where River substitutes its default of 25 attempts — 25
	// LLM calls per failing job instead of the intended 3.
	for _, tunables := range []struct{ maxConcurrent, maxAttempts *int }{
		{&cfg.Translation.MaxConcurrent, &cfg.Translation.MaxAttempts},
		{&cfg.Sentiment.MaxConcurrent, &cfg.Sentiment.MaxAttempts},
		{&cfg.Emotions.MaxConcurrent, &cfg.Emotions.MaxAttempts},
	} {
		if *tunables.maxConcurrent <= 0 {
			*tunables.maxConcurrent = 5
		}

		if *tunables.maxAttempts <= 0 {
			*tunables.maxAttempts = 3
		}
	}

	if cfg.Embedding.MaxConcurrent <= 0 {
		cfg.Embedding.MaxConcurrent = 5
	}

	if cfg.Embedding.MaxAttempts <= 0 {
		cfg.Embedding.MaxAttempts = 5
	}

	if cfg.Embedding.JobTimeout.Duration() <= 0 {
		cfg.Embedding.JobTimeout = DurationSec(defaultEmbeddingJobTimeout)
	}

	if cfg.Embedding.PreflightTimeout.Duration() <= 0 {
		cfg.Embedding.PreflightTimeout = DurationSec(defaultEmbeddingPreflightTimeout)
	}

	if cfg.Embedding.PreflightInterval.Duration() <= 0 {
		cfg.Embedding.PreflightInterval = DurationSec(defaultEmbeddingPreflightInterval)
	}

	if cfg.Embedding.PreflightSuccessTTL.Duration() <= 0 {
		cfg.Embedding.PreflightSuccessTTL = DurationSec(defaultEmbeddingPreflightSuccessTTL)
	}

	if cfg.Embedding.PreflightSnooze.Duration() <= 0 {
		cfg.Embedding.PreflightSnooze = DurationSec(defaultEmbeddingPreflightSnooze)
	}

	if cfg.Embedding.BatchSize <= 0 {
		cfg.Embedding.BatchSize = 1
	}

	if cfg.Embedding.BatchMaxWaitMs <= 0 {
		cfg.Embedding.BatchMaxWaitMs = 25
	}

	if cfg.Embedding.BatchMaxInFlight <= 0 {
		cfg.Embedding.BatchMaxInFlight = 1
	}

	if cfg.Embedding.ReconcileInterval.Duration() <= 0 {
		cfg.Embedding.ReconcileInterval = DurationSec(defaultEmbeddingReconcileInterval)
	}

	if cfg.Embedding.ReconcileRetryAfter.Duration() <= 0 {
		cfg.Embedding.ReconcileRetryAfter = DurationSec(defaultEmbeddingReconcileRetryAfter)
	}

	if cfg.Embedding.ReconcileTargetDepth <= 0 {
		cfg.Embedding.ReconcileTargetDepth = 100
	}

	if cfg.Embedding.ReconcileMaxConcurrent <= 0 {
		cfg.Embedding.ReconcileMaxConcurrent = 1
	}

	// Input caps: 0 means "unlimited", which is a value an operator may legitimately set, so
	// "unset" and "explicitly 0" have to be told apart — and cleanenv does not reliably apply
	// env-default to nested-struct fields, so the env is consulted directly (the same reason
	// TENANT_SETTINGS_CACHE_SIZE does). A negative value is rejected in validate().
	for _, cap := range []struct {
		env   string
		value *int
		def   int
	}{
		{"EMBEDDING_MAX_INPUT_BYTES", &cfg.Embedding.MaxInputBytes, defaultEmbeddingMaxInputBytes},
		{"TRANSLATION_MAX_INPUT_BYTES", &cfg.Translation.MaxInputBytes, defaultClassifyMaxInputBytes},
		{"SENTIMENT_MAX_INPUT_BYTES", &cfg.Sentiment.MaxInputBytes, defaultClassifyMaxInputBytes},
		{"EMOTIONS_MAX_INPUT_BYTES", &cfg.Emotions.MaxInputBytes, defaultClassifyMaxInputBytes},
	} {
		if _, set := os.LookupEnv(cap.env); !set {
			*cap.value = cap.def
		}
	}

	// Default the cache size only when the operator did not set it. An explicit 0 (or
	// negative) disables the cache: NewCachedTenantSettings treats size <= 0 as "no
	// caching". cleanenv does not reliably apply env-default to nested-struct fields, so
	// we cannot distinguish "unset" from an explicit "0" without consulting the env.
	const defaultTenantSettingsCacheSize = 2048
	if _, ok := os.LookupEnv("TENANT_SETTINGS_CACHE_SIZE"); !ok {
		cfg.TenantSettingsCache.Size = defaultTenantSettingsCacheSize
	}

	// Mirror the other nested DurationSec defaults: re-assert in applyDefaults because
	// cleanenv does not reliably apply env-default to nested-struct fields, and a zero TTL
	// would silently disable the cache rather than use 60s.
	const defaultTenantSettingsCacheTTLSec = 60
	if cfg.TenantSettingsCache.TTL.Duration() <= 0 {
		cfg.TenantSettingsCache.TTL = DurationSec(time.Duration(defaultTenantSettingsCacheTTLSec) * time.Second)
	}

	if _, set := os.LookupEnv("TAXONOMY_PROCESSING_MAX_BATCHES"); !set {
		cfg.Taxonomy.ProcessingMaxBatches = models.TaxonomyDefaultComputeBatches
	}

	if _, set := os.LookupEnv("TAXONOMY_PROCESSING_MAX_ACTIVE_SECONDS"); !set {
		cfg.Taxonomy.ProcessingMaxActiveSeconds = models.TaxonomyDefaultActiveComputeSeconds
	}

	const defaultTaxonomyClassificationConcurrency = 4
	if cfg.Taxonomy.ClassificationConcurrency <= 0 {
		cfg.Taxonomy.ClassificationConcurrency = defaultTaxonomyClassificationConcurrency
	}

	if cfg.Taxonomy.MinimumEmbeddedRecords <= 0 {
		cfg.Taxonomy.MinimumEmbeddedRecords = 20
	}

	const defaultPurgeLockTimeoutSec = 5
	if cfg.TenantData.PurgeLockTimeout.Duration() <= 0 {
		cfg.TenantData.PurgeLockTimeout = DurationSec(time.Duration(defaultPurgeLockTimeoutSec) * time.Second)
	}
}

func validate(cfg *Config) error {
	if cfg.Taxonomy.ProcessingMaxBatches < 1 || cfg.Taxonomy.ProcessingMaxBatches > models.TaxonomyMaximumComputeBatches ||
		cfg.Taxonomy.ProcessingMaxActiveSeconds < 1 || cfg.Taxonomy.ProcessingMaxActiveSeconds > models.TaxonomyMaximumActiveComputeSeconds {
		return ErrTaxonomyProcessingBudget
	}

	if cfg.Webhook.DeliveryMaxConcurrent <= 0 {
		return ErrWebhookDeliveryMaxConcurrent
	}

	if cfg.Webhook.DeliveryMaxAttempts <= 0 {
		return ErrWebhookDeliveryMaxAttempts
	}

	if cfg.Webhook.MaxFanOutPerEvent <= 0 {
		return ErrWebhookMaxFanOutPerEvent
	}

	if cfg.MessagePublisher.BufferSize <= 0 {
		return ErrMessagePublisherQueueMaxSize
	}

	if cfg.MessagePublisher.PerEventTimeoutSec <= 0 {
		return ErrMessagePublisherPerEventTimeout
	}

	if cfg.Server.ShutdownTimeout.Duration() <= 0 {
		return ErrShutdownTimeoutSeconds
	}

	if cfg.Webhook.MaxCount <= 0 {
		return ErrWebhookMaxCount
	}

	if cfg.Database.MinConns > cfg.Database.MaxConns {
		return ErrDatabaseMinConnsExceedsMax
	}

	if model := strings.TrimSpace(cfg.Taxonomy.EmbeddingModel); model != "" && model == strings.TrimSpace(cfg.Embedding.Model) {
		return ErrTaxonomyEmbeddingModelCollision
	}

	if cfg.Server.PublicBaseURL != "" {
		normalized, err := normalizeHTTPBaseURL(cfg.Server.PublicBaseURL, ErrInvalidPublicBaseURL)
		if err != nil {
			return err
		}

		cfg.Server.PublicBaseURL = normalized
	}

	if cfg.Embedding.BaseURL != "" {
		normalized, err := normalizeHTTPBaseURL(cfg.Embedding.BaseURL, ErrInvalidEmbeddingBaseURL)
		if err != nil {
			return err
		}

		cfg.Embedding.BaseURL = normalized
	}

	if cfg.Translation.BaseURL != "" {
		normalized, err := normalizeHTTPBaseURL(cfg.Translation.BaseURL, ErrInvalidTranslationBaseURL)
		if err != nil {
			return err
		}

		cfg.Translation.BaseURL = normalized
	}

	if cfg.Sentiment.BaseURL != "" {
		normalized, err := normalizeHTTPBaseURL(cfg.Sentiment.BaseURL, ErrInvalidSentimentBaseURL)
		if err != nil {
			return err
		}

		cfg.Sentiment.BaseURL = normalized
	}

	if cfg.Emotions.BaseURL != "" {
		normalized, err := normalizeHTTPBaseURL(cfg.Emotions.BaseURL, ErrInvalidEmotionsBaseURL)
		if err != nil {
			return err
		}

		cfg.Emotions.BaseURL = normalized
	}

	// A negative cap would read as "unlimited" to service.TextCap, which is a silently different
	// meaning from the 0 an operator writes, so reject it rather than guess. 0 is valid: no cap.
	// Below one rune is rejected too: such a cap cuts a record that starts with a longer rune to
	// nothing, handing the enrichment empty text for a record that has some.
	for _, cap := range []struct {
		value int
		err   error
	}{
		{cfg.Embedding.MaxInputBytes, ErrInvalidEmbeddingMaxInputBytes},
		{cfg.Translation.MaxInputBytes, ErrInvalidTranslationMaxInputBytes},
		{cfg.Sentiment.MaxInputBytes, ErrInvalidSentimentMaxInputBytes},
		{cfg.Emotions.MaxInputBytes, ErrInvalidEmotionsMaxInputBytes},
	} {
		if cap.value < 0 || (cap.value > 0 && cap.value < 4) {
			return cap.err
		}
	}

	// Canonicalize the fallback target language so it compares equal to tenant targets (which
	// the settings service normalizes on write). Empty is allowed (no fallback).
	if cfg.Translation.DefaultLanguage != "" {
		tag, err := language.Parse(strings.TrimSpace(cfg.Translation.DefaultLanguage))
		if err != nil {
			return ErrInvalidTranslationDefaultLanguage
		}

		cfg.Translation.DefaultLanguage = tag.String()
	}

	if cfg.Taxonomy.ServiceURL != "" {
		normalized, err := normalizeHTTPBaseURL(cfg.Taxonomy.ServiceURL, ErrInvalidTaxonomyServiceURL)
		if err != nil {
			return err
		}

		cfg.Taxonomy.ServiceURL = normalized
	}

	return nil
}

func normalizeHTTPBaseURL(raw string, sentinel error) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", sentinel
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %w", sentinel, err)
	}

	if !parsed.IsAbs() || parsed.Host == "" {
		return "", sentinel
	}

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", sentinel
	}

	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", sentinel
	}

	if parsed.User != nil {
		return "", sentinel
	}

	if parsed.Path == "/" {
		parsed.Path = ""
		parsed.RawPath = ""
	} else {
		parsed.Path = strings.TrimRight(parsed.Path, "/")
		parsed.RawPath = strings.TrimRight(parsed.RawPath, "/")
	}

	return parsed.String(), nil
}

// EnrichmentReconcileConfig governs the level-triggered sweep that keeps enrichment coverage
// complete: every eligible record ends up enriched, or classified as something the provider will
// never accept. The event path stays the fast route; this is the guarantee.
type EnrichmentReconcileConfig struct {
	// Enabled is a kill switch, on by default. Off stops the sweep entirely — the event path is
	// unaffected, so enrichment keeps working and simply stops being self-healing.
	Enabled bool `env:"ENRICHMENT_RECONCILE_ENABLED" env-default:"true"`
	// IntervalSeconds is how often a sweep runs. It does not bound throughput — TargetDepth and
	// the backfill queues' own MaxWorkers do that — so this only decides how quickly stranded work
	// is noticed.
	IntervalSeconds int `env:"ENRICHMENT_RECONCILE_INTERVAL_SECONDS" env-default:"300"`
	// TargetDepth is how many jobs each backfill queue is topped up TO, not how many are added.
	//
	// Topping up to a depth rather than enqueueing at a rate is what makes this self-regulating: a
	// sweep can only add what the workers have already drained, so river_job stays bounded whether
	// the backlog is a thousand records or fifty million, and no rate has to be guessed to match
	// drain speed. Guessing that rate too low is indistinguishable from the reconciler not running.
	TargetDepth int `env:"ENRICHMENT_RECONCILE_TARGET_DEPTH" env-default:"1000"`
}

// Interval returns the sweep interval, falling back to the default when misconfigured. A
// non-positive interval would make River's periodic scheduler reject the job outright, taking the
// reconciler silently offline — the failure this feature exists to prevent, caused by a typo.
func (c EnrichmentReconcileConfig) Interval() time.Duration {
	const defaultInterval = 300 * time.Second

	if c.IntervalSeconds <= 0 {
		return defaultInterval
	}

	return time.Duration(c.IntervalSeconds) * time.Second
}

// Depth returns the per-queue target depth, clamped on both sides. Zero or negative falls back to
// the default — a sweep that enqueues nothing looks identical to a broken reconciler. The ceiling
// bounds a fat-fingered value: the depth flows straight into one LIMIT query and one InsertMany
// batch per enrichment per tick, so an unclamped 5,000,000 would be a five-million-row insert in a
// single statement.
func (c EnrichmentReconcileConfig) Depth() int {
	const (
		defaultDepth = 1000
		maxDepth     = 100_000
	)

	if c.TargetDepth <= 0 {
		return defaultDepth
	}

	if c.TargetDepth > maxDepth {
		return maxDepth
	}

	return c.TargetDepth
}
