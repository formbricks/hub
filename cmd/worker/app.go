package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/formbricks/hub/internal/config"
	"github.com/formbricks/hub/internal/llm"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/observability"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
	"github.com/formbricks/hub/internal/workers"
)

// WorkerApp runs River workers (webhook delivery, embeddings). It does not start an HTTP server.
type WorkerApp struct {
	cfg              *config.Config
	db               *pgxpool.Pool
	river            workerRiver
	embeddingRiver   workerRiver
	embeddingStarted atomic.Bool
	preflight        *service.EmbeddingPreflight
	riverLogs        *observability.SamplingHandler
	embeddingBatch   *service.BatchingEmbeddingClient
	meterProvider    *sdkmetric.MeterProvider
	tracerProvider   *sdktrace.TracerProvider
}

// workerRiver keeps startup and shutdown testable without a database-backed River client.
type workerRiver interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	StopAndCancel(ctx context.Context) error
	Stopped() <-chan struct{}
	ID() string
}

// NewWorkerApp builds the River client with all workers and returns an app that runs only River.
func NewWorkerApp(cfg *config.Config, db *pgxpool.Pool) (*WorkerApp, error) {
	var (
		metrics        *observability.Metrics
		meterProvider  *sdkmetric.MeterProvider
		genAIUsage     llm.UsageRecorder
		tracerProvider *sdktrace.TracerProvider
		err            error
	)

	if cfg.Observability.MetricsExporter == "otlp" {
		meterProvider, err = observability.NewMeterProvider(cfg, "hub-worker")
		if err != nil {
			return nil, fmt.Errorf("create meter provider: %w", err)
		}

		if meterProvider != nil {
			metrics, err = observability.NewMetrics(meterProvider.Meter("hub"))
			if err != nil {
				_ = observability.ShutdownMeterProvider(context.Background(), meterProvider)

				return nil, fmt.Errorf("create metrics: %w", err)
			}

			// hub-worker is where the provider calls happen, so it is where their cost is
			// observable. A nil recorder (metrics disabled) leaves the clients behaving exactly
			// as before.
			genAIUsage, err = observability.NewGenAIMetrics(meterProvider.Meter("hub"))
			if err != nil {
				_ = observability.ShutdownMeterProvider(context.Background(), meterProvider)

				return nil, fmt.Errorf("create gen_ai metrics: %w", err)
			}
		}
	}

	if cfg.Observability.TracesExporter != "" {
		tracerProvider, err = observability.NewTracerProvider(cfg, "hub-worker")
		if err != nil {
			if meterProvider != nil {
				_ = observability.ShutdownMeterProvider(context.Background(), meterProvider)
			}

			return nil, fmt.Errorf("create tracer provider: %w", err)
		}
	}

	webhooksRepo := repository.NewWebhooksRepository(db)

	var (
		webhookMetrics     observability.WebhookMetrics
		embeddingMetrics   observability.EmbeddingMetrics
		translationMetrics observability.TranslationMetrics
		sentimentMetrics   observability.SentimentMetrics
		emotionsMetrics    observability.EmotionsMetrics
	)

	if metrics != nil {
		webhookMetrics = metrics.Webhooks
		embeddingMetrics = metrics.Embeddings
		translationMetrics = metrics.Translation
		sentimentMetrics = metrics.Sentiment
		emotionsMetrics = metrics.Emotions
	}

	webhookSender := service.NewWebhookSenderImpl(
		webhooksRepo, webhookMetrics, service.NewSSRFPolicy(cfg.Webhook.URLBlacklist, cfg.Webhook.AllowedCIDRs),
		cfg.Webhook.HTTPTimeout.Duration(), nil)

	// hub-worker performs feedback-records purges; it never enqueues them (the API does), so the
	// service is built without an inserter.
	tenantDataRepo := repository.NewTenantDataRepository(db, cfg.TenantData.PurgeLockTimeout.Duration())
	feedbackRecordsPurgeService := service.NewFeedbackRecordsPurgeService(tenantDataRepo, nil)

	reconcileService := newEnrichmentReconcileService(cfg, db)

	deps := workers.RiverDeps{
		WebhooksRepo:       webhooksRepo,
		WebhookSender:      webhookSender,
		WebhookHTTPTimeout: cfg.Webhook.HTTPTimeout.Duration(),
		WebhookMetrics:     webhookMetrics,

		FeedbackRecordsPurgeService: feedbackRecordsPurgeService,

		// hub-worker is the only process that works enrichment jobs, so it is the only one that
		// can observe a failure and the only one that records them. The backfill commands register
		// workers but never Start() a client, so they never reach this path.
		Failures: repository.NewEnrichmentFailuresRepository(db),
		// The worker is where a terminal give-up is observed, so it is where the counter lives.
		// nil when metrics are disabled, which the worker treats as "do not record".
		FailureMetrics: failureMetrics(metrics),
		// Same shape and nil-guard as FailureMetrics: the counter lives where the trimming is
		// observed (the worker), and a disabled-metrics deployment simply records nothing.
		TrimmedMetrics: trimmedMetrics(metrics),
		// nil when the sweep is switched off or no enrichment is configured, which leaves the
		// reconcile worker and its queue unregistered rather than registered-and-idle.
		ReconcileSweeper: reconcileSweeperOrNil(reconcileService),
		ReconcileMetrics: reconcileMetrics(metrics),
	}

	providerName, embeddingModel := embeddingProviderAndModel(cfg)

	taxonomyDispatcher, taxonomyProcessor, err := newTaxonomyJobServices(cfg, db)
	if err != nil {
		shutdownObservability(context.Background(), meterProvider, tracerProvider)

		return nil, err
	}

	if taxonomyDispatcher != nil {
		deps.TaxonomyBatchProcessor = taxonomyProcessor
		deps.TaxonomyJobDispatcher = taxonomyDispatcher
	}

	taxonomyEmbeddingModel := service.TaxonomyEmbeddingModel(embeddingModel, cfg.Taxonomy.EmbeddingModel)

	taxonomyEmbeddingEnqueueModel := taxonomyEmbeddingModel

	if providerName == "" {
		taxonomyEmbeddingEnqueueModel = ""
	}

	var (
		translationRecordsService *service.FeedbackRecordsService
		embeddingBatch            *service.BatchingEmbeddingClient
		embeddingReconcileService *service.EmbeddingReconcileService
		preflight                 *service.EmbeddingPreflight
	)
	if providerName == "" && (cfg.Embedding.Provider != "" || cfg.Embedding.Model != "") {
		preflight = service.NewFailedEmbeddingPreflight(service.PreflightInvalidConfig)
		slog.Warn("embedding configuration invalid; embedding queues will remain paused", "reason", service.PreflightInvalidConfig)
	}

	if providerName != "" && !embeddingPreflightTimingValid(cfg) {
		preflight = service.NewFailedEmbeddingPreflight(service.PreflightInvalidConfig)
		slog.Warn("embedding preflight timing invalid; embedding queues will remain paused", "reason", service.PreflightInvalidConfig)
	}

	//nolint:nestif // keep provider validation, client creation, and job wiring in one guarded path
	if providerName != "" && preflight == nil {
		embeddingCfg := service.EmbeddingClientConfig{
			UsageRecorder:         genAIUsage,
			Provider:              providerName,
			ProviderAPIKey:        cfg.Embedding.ProviderAPIKey,
			Model:                 embeddingModel,
			ExpectedResponseModel: cfg.Embedding.ResponseModel,
			BaseURL:               cfg.Embedding.BaseURL,
			HTTPDisableKeepAlives: cfg.Embedding.HTTPDisableKeepAlives,
			Normalize:             cfg.Embedding.Normalize,
			GoogleCloudProject:    cfg.Embedding.GoogleCloudProject,
			GoogleCloudLocation:   cfg.Embedding.GoogleCloudLocation,
		}
		if err := service.ValidateEmbeddingConfig(embeddingCfg); err != nil {
			reason := service.PreflightInvalidConfig
			if errors.Is(err, service.ErrEmbeddingProviderAPIKey) {
				reason = service.PreflightAuth
			}

			preflight = service.NewFailedEmbeddingPreflight(reason)
			slog.Warn("embedding configuration invalid; embedding queues will remain paused", "reason", reason)
		} else {
			slog.Info("embedding worker configured",
				"provider", providerName,
				"http_disable_keep_alives", cfg.Embedding.HTTPDisableKeepAlives,
			)

			embeddingClient, err := service.NewEmbeddingClient(context.Background(), embeddingCfg)
			if err != nil {
				// Credential discovery can recover while this worker remains up. The preflight
				// retries setup before any embedding queue begins consuming jobs.
				if providerName == service.EmbeddingProviderOpenAI {
					embeddingClient = service.NewRetryingBatchEmbeddingClient(embeddingCfg)
				} else {
					embeddingClient = service.NewRetryingEmbeddingClient(embeddingCfg)
				}

				slog.Warn("embedding client initialization deferred", "reason", service.PreflightAuth)
			}

			preflight = service.NewEmbeddingPreflight(
				embeddingClient, cfg.Embedding.BatchSize,
				cfg.Embedding.PreflightTimeout.Duration(), cfg.Embedding.PreflightSuccessTTL.Duration(),
			)

			if batchClient, enabled := service.NewBatchingEmbeddingClient(
				embeddingClient,
				service.EmbeddingBatchConfig{
					BatchSize:   cfg.Embedding.BatchSize,
					MaxWait:     time.Duration(cfg.Embedding.BatchMaxWaitMs) * time.Millisecond,
					MaxInFlight: cfg.Embedding.BatchMaxInFlight,
				},
				embeddingMetrics,
			); enabled {
				embeddingClient = batchClient
				embeddingBatch = batchClient

				slog.Info("embedding document batching enabled",
					"batch_size", cfg.Embedding.BatchSize,
					"max_wait_ms", cfg.Embedding.BatchMaxWaitMs,
					"max_in_flight", cfg.Embedding.BatchMaxInFlight,
				)
			} else if cfg.Embedding.BatchSize > 1 {
				slog.Info("embedding document batching unavailable for provider; using single requests",
					"provider", providerName)
			}

			feedbackRecordsRepo := repository.NewFeedbackRecordsRepository(db)
			embeddingsRepo := repository.NewEmbeddingsRepository(db)
			feedbackRecordsService := service.NewFeedbackRecordsService(
				feedbackRecordsRepo,
				embeddingsRepo,
				embeddingModel,
				nil,
				nil,
				service.EmbeddingsQueueName,
				cfg.Embedding.MaxAttempts,
				"", // translation default unused: this service handles embeddings only
			)
			docPrefix := service.EmbeddingPrefixForProvider(providerName)

			deps.EmbeddingService = feedbackRecordsService
			deps.EmbeddingClient = embeddingClient
			deps.EmbeddingDocPrefix = docPrefix
			deps.EmbeddingMetrics = embeddingMetrics
			deps.EmbeddingPreflight = preflight

			if embeddingReconcileConfigured(cfg) {
				targets := embeddingReconcileTargets(cfg, embeddingModel, taxonomyEmbeddingModel)
				embeddingReconcileService = service.NewEmbeddingReconcileService(
					embeddingsRepo,
					targets,
					cfg.Embedding.ReconcileTargetDepth,
					cfg.Embedding.MaxAttempts,
					cfg.Embedding.ReconcileRetryAfter.Duration(),
				)
				deps.EmbeddingReconcileSweeper = embeddingReconcileService

				slog.Info("embedding reconciliation configured",
					"targets", len(targets),
					"interval", cfg.Embedding.ReconcileInterval.Duration(),
					"retry_after", cfg.Embedding.ReconcileRetryAfter.Duration(),
					"target_depth", cfg.Embedding.ReconcileTargetDepth,
					"max_concurrent", cfg.Embedding.ReconcileMaxConcurrent,
				)
			}
		}
	}

	if cfg.Translation.Enabled() {
		translationCfg := service.TranslationClientConfig{
			UsageRecorder:       genAIUsage,
			Provider:            cfg.Translation.Provider,
			ProviderAPIKey:      cfg.Translation.ProviderAPIKey,
			Model:               cfg.Translation.Model,
			BaseURL:             cfg.Translation.BaseURL,
			GoogleCloudProject:  cfg.Translation.GoogleCloudProject,
			GoogleCloudLocation: cfg.Translation.GoogleCloudLocation,
		}

		translationClient, err := service.NewTranslationClient(context.Background(), translationCfg)
		if err != nil {
			shutdownObservability(context.Background(), meterProvider, tracerProvider)

			return nil, fmt.Errorf("translation config: %w", err)
		}

		// The translation worker only reads the record and writes the translation, so
		// the raw embedding params are unused here. The taxonomy embedding params let
		// successful translation writes enqueue translated taxonomy re-embedding.
		translationRecordsRepo := repository.NewFeedbackRecordsRepository(db)
		translationRecordsService = service.NewFeedbackRecordsService(
			translationRecordsRepo,
			nil,
			"",
			nil,
			nil,
			service.EmbeddingsQueueName,
			cfg.Embedding.MaxAttempts,
			cfg.Translation.DefaultLanguage,
		)

		deps.TranslationService = translationRecordsService
		deps.TranslationClient = translationClient
		deps.TranslationMetrics = translationMetrics
		deps.TranslationBackfillService = translationRecordsService
		deps.TranslationMaxAttempts = cfg.Translation.MaxAttempts
	}

	if cfg.Sentiment.Enabled() {
		sentimentClient, err := service.NewSentimentClient(context.Background(), service.SentimentClientConfig{
			UsageRecorder:       genAIUsage,
			Provider:            cfg.Sentiment.Provider,
			ProviderAPIKey:      cfg.Sentiment.ProviderAPIKey,
			Model:               cfg.Sentiment.Model,
			BaseURL:             cfg.Sentiment.BaseURL,
			GoogleCloudProject:  cfg.Sentiment.GoogleCloudProject,
			GoogleCloudLocation: cfg.Sentiment.GoogleCloudLocation,
		})
		if err != nil {
			shutdownObservability(context.Background(), meterProvider, tracerProvider)

			return nil, fmt.Errorf("sentiment config: %w", err)
		}

		// The sentiment worker only reads the record and writes the sentiment, so the
		// embedding/translation-specific service params are unused here.
		sentimentRecordsRepo := repository.NewFeedbackRecordsRepository(db)
		sentimentRecordsService := service.NewFeedbackRecordsService(
			sentimentRecordsRepo, nil, "", nil, nil, "", 0, "")

		// The worker re-checks the per-directory sentiment gate (the enqueue provider fails open on a
		// settings-read error), so it needs its own tenant-settings reader. Read uncached so the gate
		// stays authoritative: a toggle takes effect on the next job, and there is no settings-write
		// cache-eviction hook in this process (writes go through hub-api).
		sentimentSettingsService := service.NewTenantSettingsService(repository.NewTenantSettingsRepository(db))

		deps.SentimentService = sentimentRecordsService
		deps.SentimentResolver = sentimentSettingsService
		deps.SentimentClient = sentimentClient
		deps.SentimentMetrics = sentimentMetrics
	}

	if cfg.Emotions.Enabled() {
		emotionsClient, err := service.NewEmotionsClient(context.Background(), service.EmotionsClientConfig{
			UsageRecorder:       genAIUsage,
			Provider:            cfg.Emotions.Provider,
			ProviderAPIKey:      cfg.Emotions.ProviderAPIKey,
			Model:               cfg.Emotions.Model,
			BaseURL:             cfg.Emotions.BaseURL,
			GoogleCloudProject:  cfg.Emotions.GoogleCloudProject,
			GoogleCloudLocation: cfg.Emotions.GoogleCloudLocation,
		})
		if err != nil {
			shutdownObservability(context.Background(), meterProvider, tracerProvider)

			return nil, fmt.Errorf("emotions config: %w", err)
		}

		// The emotions worker only reads the record and writes the emotions, so the
		// embedding/translation-specific service params are unused here.
		emotionsRecordsRepo := repository.NewFeedbackRecordsRepository(db)
		emotionsRecordsService := service.NewFeedbackRecordsService(
			emotionsRecordsRepo, nil, "", nil, nil, "", 0, "")

		// The worker re-checks the per-directory emotions gate (the enqueue provider fails open on a
		// settings-read error), so it needs its own tenant-settings reader. Read uncached so the gate
		// stays authoritative: a toggle takes effect on the next job, and there is no settings-write
		// cache-eviction hook in this process (writes go through hub-api).
		emotionsSettingsService := service.NewTenantSettingsService(repository.NewTenantSettingsRepository(db))

		deps.EmotionsService = emotionsRecordsService
		deps.EmotionsResolver = emotionsSettingsService
		deps.EmotionsClient = emotionsClient
		deps.EmotionsMetrics = emotionsMetrics
	}

	if meterProvider != nil {
		if err := observability.RegisterEmbeddingPreflightGauge(meterProvider.Meter("hub"), func() (bool, string, string) {
			if preflight == nil {
				return true, "disabled", "disabled"
			}

			return preflight.Ready(), string(preflight.Reason()), string(preflight.LastFailureReason())
		}); err != nil {
			shutdownObservability(context.Background(), meterProvider, tracerProvider)

			return nil, fmt.Errorf("embedding preflight metrics: %w", err)
		}
	}

	riverWorkers, queues := workers.NewRiverWorkersAndQueues(cfg, deps)
	coreQueues, embeddingQueues := splitEmbeddingQueues(queues)

	periodicJobs := append(reconcilePeriodicJobs(cfg, reconcileService != nil, embeddingReconcileService != nil),
		taxonomyPeriodicJobs(taxonomyDispatcher != nil)...)
	riverCfg, riverLogs := newRiverConfig(cfg, riverWorkers, coreQueues, periodicJobs)

	riverClient, err := river.NewClient(riverpgxv5.New(db), riverCfg)
	if err != nil {
		shutdownObservability(context.Background(), meterProvider, tracerProvider)

		return nil, fmt.Errorf("create River client: %w", err)
	}

	var embeddingRiver *river.Client[pgx.Tx]

	if len(embeddingQueues) > 0 {
		embeddingCfg := *riverCfg
		embeddingCfg.Queues = embeddingQueues

		embeddingCfg.PeriodicJobs = reconcilePeriodicJobs(cfg, reconcileService != nil, embeddingReconcileService != nil)
		if embeddingCfg.ID != "" {
			embeddingCfg.ID += "-embeddings"
		}

		embeddingRiver, err = river.NewClient(riverpgxv5.New(db), &embeddingCfg)
		if err != nil {
			shutdownObservability(context.Background(), meterProvider, tracerProvider)

			return nil, fmt.Errorf("create embedding River client: %w", err)
		}
	}

	// A translation write enqueues its taxonomy re-embed in the same transaction (ENG-2792). Only
	// the job's model, queue and attempts matter here: the worker reads the record's content.
	if translationRecordsService != nil && taxonomyEmbeddingEnqueueModel != "" && embeddingRiver != nil {
		translationRecordsService.SetEmbeddingEnqueuer(service.NewEmbeddingEnqueuer(
			embeddingRiver,
			service.NewEmbeddingJobBuilderForInputKind(
				taxonomyEmbeddingEnqueueModel,
				service.EmbeddingsQueueName,
				cfg.Embedding.MaxAttempts,
				"",
				0,
				nil,
				models.EmbeddingInputKindTaxonomyTranslated,
			),
		))
	}

	if reconcileService != nil {
		reconcileService.SetInserter(riverClient)
	}

	if taxonomyDispatcher != nil {
		taxonomyDispatcher.SetInserter(riverClient)
	}

	if embeddingReconcileService != nil {
		embeddingReconcileService.SetInserter(riverClient)
	}

	return &WorkerApp{
		cfg:            cfg,
		db:             db,
		river:          riverClient,
		embeddingRiver: embeddingRiver,
		preflight:      preflight,
		riverLogs:      riverLogs,
		embeddingBatch: embeddingBatch,
		meterProvider:  meterProvider,
		tracerProvider: tracerProvider,
	}, nil
}

// riverLogSampling caps River's lines at 10 per second for each level, message and job kind, then
// passes 1 in 100, with a summary of what was dropped. Normal operation stays well below the cap. In
// a provider outage, where every attempt fails, an embedding worker at local test concurrency logged
// about 100 lines a second, and production concurrency is several times that. The cap turns it into
// about 20 lines a second for each failing job kind. River names the kind job_kind on job-error lines
// and kind on its stuck, panic and unhandled-kind lines.
var riverLogSampling = observability.LogSamplingConfig{
	Window:     time.Second,
	First:      riverLogSamplingFirst,
	Thereafter: riverLogSamplingThereafter,
	KeyAttrs:   []string{"job_kind", "kind"},
}

const (
	riverLogSamplingFirst      = 10
	riverLogSamplingThereafter = 100
)

// newRiverConfig assembles the River client configuration for hub-worker.
//
// Logger must write through the handler observability.SetupLogging installs, so River's own lines
// get the same level and format (LOG_LEVEL, LOG_FORMAT) as the rest of hub-worker.
// Left nil, River falls back to a private text logger at WARN on stdout. That filters out the INFO
// lines River writes for every failed attempt ("Job errored; retrying", "Job errored"), so a failing
// job left no trace outside river_job.errors, and River's WARN/ERROR lines came out as plain text in
// a JSON log stream.
//
// River's levels are passed through unchanged. River logs a job error at INFO on purpose: it treats
// a failed attempt as routine and leaves severity to the application. Here severity belongs to the
// workers, which log their own failures at WARN/ERROR with domain context and record failed_final
// metrics. River's line is the uniform record that every failure gets, including those of workers
// that do not log.
//
// River's lines are sampled (riverLogSampling), because that per-attempt line scales with
// throughput when a dependency is down: every attempt fails as fast as the workers can pick jobs up.
// The Hub's own lines are not sampled. The sampling handler is returned so Shutdown can flush the
// counts of lines it dropped last.
func newRiverConfig(
	cfg *config.Config, riverWorkers *river.Workers, queues map[string]river.QueueConfig, periodicJobs []*river.PeriodicJob,
) (*river.Config, *observability.SamplingHandler) {
	riverLogs := observability.NewSamplingHandler(slog.Default().Handler(), riverLogSampling)

	riverCfg := &river.Config{
		Logger:       slog.New(riverLogs),
		Queues:       queues,
		Workers:      riverWorkers,
		PeriodicJobs: periodicJobs,
	}

	if cfg.River.JobTimeoutSec.Duration() > 0 {
		riverCfg.JobTimeout = cfg.River.JobTimeoutSec.Duration()
	}

	if cfg.River.RescueStuckJobsAfterSec.Duration() > 0 {
		riverCfg.RescueStuckJobsAfter = cfg.River.RescueStuckJobsAfterSec.Duration()
	}

	if cfg.River.CompletedJobRetentionSec >= 0 {
		riverCfg.CompletedJobRetentionPeriod = time.Duration(cfg.River.CompletedJobRetentionSec) * time.Second
	} else {
		riverCfg.CompletedJobRetentionPeriod = -1
	}

	if cfg.River.ClientID != "" {
		riverCfg.ID = cfg.River.ClientID
	}

	return riverCfg, riverLogs
}

func splitEmbeddingQueues(queues map[string]river.QueueConfig) (
	map[string]river.QueueConfig, map[string]river.QueueConfig,
) {
	core := make(map[string]river.QueueConfig, len(queues))
	embedding := make(map[string]river.QueueConfig)

	for name, queue := range queues {
		switch name {
		case service.EmbeddingsQueueName, service.EmbeddingsReconcileQueueName, service.EmbeddingReconcileQueueName:
			embedding[name] = queue
		default:
			core[name] = queue
		}
	}

	return core, embedding
}

// embeddingReconcileConfigured reports whether automatic embedding repair runs: it is opt-in and
// needs an embedding provider and model.
func embeddingReconcileConfigured(cfg *config.Config) bool {
	return cfg.Embedding.ReconcileEnabled &&
		cfg.Embedding.Provider != "" && cfg.Embedding.Model != ""
}

// embeddingReconcileTargets lists the embeddings the sweep keeps complete: the raw search embedding
// always, and the taxonomy embedding when taxonomy is configured, so the worker never spends
// provider calls on taxonomy-only vectors nothing will read. Translation is intentionally not a
// gate: taxonomy input falls back to the source text when a deployment does not translate.
func embeddingReconcileTargets(
	cfg *config.Config, embeddingModel, taxonomyEmbeddingModel string,
) []service.EmbeddingReconcileTarget {
	targets := []service.EmbeddingReconcileTarget{
		{Model: embeddingModel, InputKind: models.EmbeddingInputKindRaw},
	}

	if cfg.Taxonomy.ServiceURL != "" && taxonomyEmbeddingModel != "" {
		targets = append(targets, service.EmbeddingReconcileTarget{
			Model: taxonomyEmbeddingModel, InputKind: models.EmbeddingInputKindTaxonomyTranslated,
		})
	}

	return targets
}

// embeddingProviderAndModel returns (canonical provider, model) when embeddings are enabled
// (provider and model set and supported). Otherwise ("", "").
func embeddingProviderAndModel(cfg *config.Config) (provider, model string) {
	if cfg.Embedding.Provider == "" || cfg.Embedding.Model == "" {
		return "", ""
	}

	providerCanonical := service.NormalizeEmbeddingProvider(cfg.Embedding.Provider)
	if _, ok := service.SupportedEmbeddingProviders()[providerCanonical]; !ok {
		return "", ""
	}

	return providerCanonical, cfg.Embedding.Model
}

func embeddingPreflightTimingValid(cfg *config.Config) bool {
	return cfg.Embedding.PreflightInterval.Duration() > 0 &&
		cfg.Embedding.PreflightInterval.Duration() < cfg.Embedding.PreflightSuccessTTL.Duration()
}

var (
	errCoreRiverStopped      = errors.New("core River client stopped unexpectedly")
	errEmbeddingRiverStopped = errors.New("embedding River client stopped unexpectedly")
)

// Run starts unrelated queues immediately and embedding queues after a successful preflight.
func (a *WorkerApp) Run(ctx context.Context) error {
	if err := setEmbeddingReadiness(time.Time{}); err != nil {
		return fmt.Errorf("clear embedding readiness: %w", err)
	}

	if err := a.river.Start(ctx); err != nil {
		return fmt.Errorf("river start: %w", err)
	}

	slog.Info("Worker running", "client_id", a.river.ID())

	//nolint:nestif // disabled and enabled readiness have distinct worker lifecycles
	if a.preflight == nil {
		select {
		case <-ctx.Done():
		case <-a.river.Stopped():
			if ctx.Err() == nil {
				a.stopRiverClients(ctx)

				return errCoreRiverStopped
			}
		}
	} else {
		interval := a.cfg.Embedding.PreflightInterval.Duration()
		if interval <= 0 {
			interval = time.Minute
		}

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		previous := service.EmbeddingPreflightReason("")
		previousFailure := service.EmbeddingPreflightReason("")

		var embeddingStopped <-chan struct{}

		for ctx.Err() == nil {
			a.preflight.Probe(ctx)
			reason := a.preflight.Reason()
			lastFailure := a.preflight.LastFailureReason()

			ready := a.preflight.Ready()
			if err := setEmbeddingReadiness(a.preflight.ExpiresAt()); err != nil {
				// Provider readiness alone controls embedding consumption; the marker serves only the exec probe.
				slog.Error("embedding readiness state write failed", "reason", "state_file")
			}

			if reason != previous || lastFailure != previousFailure {
				slog.Info("embedding provider readiness changed", "reason", reason, "last_failure", lastFailure, "ready", ready)
				previous = reason
				previousFailure = lastFailure
			}

			if ready && a.embeddingRiver != nil && !a.embeddingStarted.Load() {
				if err := a.embeddingRiver.Start(ctx); err != nil {
					_ = setEmbeddingReadiness(time.Time{})

					a.stopRiverClients(ctx)

					return fmt.Errorf("start embedding River client: %w", err)
				}

				a.embeddingStarted.Store(true)
				embeddingStopped = a.embeddingRiver.Stopped()
			}

			select {
			case <-ctx.Done():
			case <-a.river.Stopped():
				if ctx.Err() == nil {
					_ = setEmbeddingReadiness(time.Time{})

					a.stopRiverClients(ctx)

					return errCoreRiverStopped
				}
			case <-embeddingStopped:
				if ctx.Err() == nil {
					_ = setEmbeddingReadiness(time.Time{})

					a.stopRiverClients(ctx)

					return errEmbeddingRiverStopped
				}
			case <-ticker.C:
			}
		}
	}

	_ = setEmbeddingReadiness(time.Time{})

	a.stopRiverClients(ctx)

	if a.embeddingBatch != nil {
		batchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), embeddingBatchFlushTimeout)
		defer cancel()

		if err := a.embeddingBatch.Shutdown(batchCtx); err != nil {
			return fmt.Errorf("embedding batch shutdown: %w", err)
		}
	}

	return nil
}

//nolint:funcorder // shutdown helper stays beside Run, which owns both River clients
func (a *WorkerApp) stopRiverClients(ctx context.Context) {
	var group sync.WaitGroup

	stop := func(client workerRiver) {
		defer group.Done()

		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cfg.Server.ShutdownTimeout.Duration())
		defer cancel()

		if err := client.Stop(stopCtx); err != nil {
			slog.Warn("river graceful stop did not finish in time; cancelling running jobs", "error", err)

			cancelCtx, cancelHard := context.WithTimeout(context.WithoutCancel(ctx), riverStopAndCancelTimeout)
			defer cancelHard()

			_ = client.StopAndCancel(cancelCtx)
		}
	}

	group.Add(1)

	go stop(a.river)

	if a.embeddingStarted.Load() {
		group.Add(1)

		go stop(a.embeddingRiver)
	}

	group.Wait()
}

// riverStopAndCancelTimeout bounds the escalated (job-cancelling) stop after the graceful stop
// timed out; kept short so the pod exits within the orchestrator's termination grace period.
const riverStopAndCancelTimeout = 5 * time.Second

// embeddingBatchFlushTimeout bounds the one final partial-batch flush without extending River's
// graceful shutdown by another full server shutdown period.
const embeddingBatchFlushTimeout = 5 * time.Second

func shutdownObservability(ctx context.Context, meter *sdkmetric.MeterProvider, tracer *sdktrace.TracerProvider) {
	if tracer != nil {
		_ = observability.ShutdownTracerProvider(ctx, tracer)
	}

	if meter != nil {
		_ = observability.ShutdownMeterProvider(ctx, meter)
	}
}

// Shutdown stops River and observability.
// River's Stop is idempotent: on normal shutdown, Run's goroutine already calls Stop when ctx is cancelled,
// so Shutdown may call Stop again; that is intentional and safe—do not "fix" by removing this call.
func (a *WorkerApp) Shutdown(ctx context.Context) (err error) {
	if stopErr := a.river.Stop(ctx); stopErr != nil {
		err = fmt.Errorf("river stop: %w", stopErr)
	}

	if a.embeddingStarted.Load() {
		if stopErr := a.embeddingRiver.Stop(ctx); stopErr != nil && err == nil {
			err = fmt.Errorf("embedding river stop: %w", stopErr)
		}
	}

	if a.embeddingBatch != nil {
		if batchErr := a.embeddingBatch.Shutdown(ctx); batchErr != nil {
			if err == nil {
				err = fmt.Errorf("embedding batch shutdown: %w", batchErr)
			} else {
				slog.Error("shutdown embedding batcher", "error", batchErr)
			}
		}
	}

	if a.tracerProvider != nil {
		if obsErr := observability.ShutdownTracerProvider(ctx, a.tracerProvider); obsErr != nil {
			if err == nil {
				err = obsErr
			} else {
				slog.Error("shutdown tracer provider", "error", obsErr)
			}
		}
	}

	if a.meterProvider != nil {
		if obsErr := observability.ShutdownMeterProvider(ctx, a.meterProvider); obsErr != nil {
			if err == nil {
				err = obsErr
			} else {
				slog.Error("shutdown meter provider", "error", obsErr)
			}
		}
	}

	// Last, so River has stopped logging: report the lines the sampler dropped in each key's last
	// window, which no later line would otherwise trigger. Best effort if River's stop timed out with
	// jobs still running, since a job failing after this flush is not reported.
	if flushErr := a.riverLogs.Flush(ctx); flushErr != nil {
		slog.Error("flush River log sampling summaries", "error", flushErr)
	}

	return err
}

// failureMetrics pulls the enrichment failure metrics off the aggregate, tolerating metrics being
// disabled entirely (a nil *Metrics), which is the default for a deployment with no OTLP exporter.
func failureMetrics(metrics *observability.Metrics) observability.EnrichmentFailureMetrics {
	if metrics == nil {
		return nil
	}

	return metrics.EnrichmentFailures
}

// reconcileMetrics is failureMetrics for the sweep's own signals. Same nil-guard: a typed nil
// inside a non-nil interface would pass the worker's "metrics != nil" check and panic on the
// first sweep.
func reconcileMetrics(metrics *observability.Metrics) observability.EnrichmentReconcileMetrics {
	if metrics == nil {
		return nil
	}

	return metrics.EnrichmentReconcile
}

// trimmedMetrics is failureMetrics for the input-cap counter (ENG-3908): nil in, nil out, so a
// deployment without metrics never records a trim.
func trimmedMetrics(metrics *observability.Metrics) observability.EnrichmentTrimmedMetrics {
	if metrics == nil {
		return nil
	}

	return metrics.EnrichmentTrimmed
}

// newEnrichmentReconcileService builds the sweep, or returns nil when it should not run: the kill
// switch is off, or the deployment has no enrichment provider at all and so has nothing to sweep
// for.
func newEnrichmentReconcileService(cfg *config.Config, db *pgxpool.Pool) *service.EnrichmentReconcileService {
	if !cfg.EnrichmentReconcile.Enabled {
		slog.Info("enrichment reconcile: disabled by configuration; enrichment coverage is " +
			"event-driven only and will not self-heal")

		return nil
	}

	// The three record-level enrichments; embeddings has no failure markers and no pending-set
	// query, so it is not swept.
	const recordLevelEnrichments = 3

	specs := make([]service.EnrichmentSweepSpec, 0, recordLevelEnrichments)

	if cfg.Translation.Enabled() {
		specs = append(specs, service.EnrichmentSweepSpec{
			Name: models.EnrichmentNameTranslation, MaxAttempts: cfg.Translation.MaxAttempts,
		})
	}

	if cfg.Sentiment.Enabled() {
		specs = append(specs, service.EnrichmentSweepSpec{
			Name: models.EnrichmentNameSentiment, MaxAttempts: cfg.Sentiment.MaxAttempts,
		})
	}

	if cfg.Emotions.Enabled() {
		specs = append(specs, service.EnrichmentSweepSpec{
			Name: models.EnrichmentNameEmotions, MaxAttempts: cfg.Emotions.MaxAttempts,
		})
	}

	if len(specs) == 0 {
		return nil
	}

	slog.Info("enrichment reconcile: enabled",
		"enrichments", len(specs),
		"interval", cfg.EnrichmentReconcile.Interval(),
		"target_depth", cfg.EnrichmentReconcile.Depth())

	return service.NewEnrichmentReconcileService(service.NewEnrichmentReconcileServiceParams{
		Repo:        repository.NewEnrichmentReconcileRepository(db),
		DefaultLang: cfg.Translation.DefaultLanguage,
		TargetDepth: cfg.EnrichmentReconcile.Depth(),
		Specs:       specs,
	})
}

// reconcileSweeperOrNil converts a nil *EnrichmentReconcileService into a nil interface. Returning
// the typed nil directly would give the worker registry a non-nil interface holding a nil pointer,
// which registers the worker and panics on the first sweep.
func reconcileSweeperOrNil(svc *service.EnrichmentReconcileService) workers.ReconcileSweeper {
	if svc == nil {
		return nil
	}

	return svc
}

// reconcileSweepSchedule is one periodic sweep's schedule, split out so it can be asserted on
// without standing up a River client or a database.
type reconcileSweepSchedule struct {
	interval time.Duration
	args     river.JobArgs
	opts     *river.InsertOpts
}

// reconcileSweepSchedules returns the schedules for the sweeps that are enabled.
//
// This exists as its own function because the two sweeps are independent and appended to the same
// slice, which is a shape that loses work silently: assign instead of append, or resolve a merge
// by keeping one side, and one reconciler simply never runs. Nothing about that fails — it builds,
// every test passes, and the only symptom is coverage quietly not converging weeks later. Keeping
// the selection here means a test can hold both sweeps to being present.
//
// River runs periodic jobs from the ELECTED LEADER only, which is the whole reason the sweeps are
// scheduled this way rather than by a ticker in this process: with several hub-workers deployed, a
// ticker would have every replica sweeping at once.
//
// The scheduler keeps its state in memory, so a restart or a leader change starts the cycle over.
// That costs nothing here — the sweeps are level-triggered, so a missed tick is invisible and an
// extra one finds a queue already at depth and does nothing. RunOnStart is on for the same reason:
// after a deploy, converging sooner is strictly better than waiting out a full interval.
func reconcileSweepSchedules(
	cfg *config.Config, enrichmentSweep, embeddingSweep bool,
) []reconcileSweepSchedule {
	var schedules []reconcileSweepSchedule

	if enrichmentSweep {
		schedules = append(schedules, reconcileSweepSchedule{
			interval: cfg.EnrichmentReconcile.Interval(),
			args:     service.EnrichmentReconcileArgs{},
			opts: &river.InsertOpts{
				Queue: service.EnrichmentReconcileQueueName,
				// ONE attempt, deliberately. A failed sweep needs no retry — the next scheduled
				// tick IS the retry, and it sees the same backlog. With River's default 25
				// attempts a failing sweep's backoff grows past the tick interval, and because the
				// retryable job holds the unique key, every subsequent tick would be skipped as a
				// duplicate: a DB blip would then silence reconciliation for hours, not minutes.
				MaxAttempts: 1,
				// Uniqueness across the in-flight states, so a tick arriving while the previous
				// sweep is still running collapses into it instead of queueing a second scan.
				UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: service.InFlightUniqueStates()},
			},
		})
	}

	if embeddingSweep {
		schedules = append(schedules, reconcileSweepSchedule{
			interval: cfg.Embedding.ReconcileInterval.Duration(),
			args:     service.EmbeddingReconcileArgs{},
			opts: &river.InsertOpts{
				Queue:       service.EmbeddingReconcileQueueName,
				MaxAttempts: 1,
				// The same in-flight set the enrichment sweep uses, via the shared helper rather
				// than a second copy: the helper's doc explains why getting this set wrong is
				// silent in both directions.
				UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: service.InFlightUniqueStates()},
			},
		})
	}

	return schedules
}

// reconcilePeriodicJobs turns the enabled schedules into River periodic jobs.
func reconcilePeriodicJobs(
	cfg *config.Config, enrichmentSweep, embeddingSweep bool,
) []*river.PeriodicJob {
	schedules := reconcileSweepSchedules(cfg, enrichmentSweep, embeddingSweep)
	jobs := make([]*river.PeriodicJob, 0, len(schedules))

	for _, schedule := range schedules {
		jobs = append(jobs, river.NewPeriodicJob(
			river.PeriodicInterval(schedule.interval),
			func() (river.JobArgs, *river.InsertOpts) { return schedule.args, schedule.opts },
			&river.PeriodicJobOpts{RunOnStart: true},
		))
	}

	return jobs
}
