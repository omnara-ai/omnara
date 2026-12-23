package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/config"
	"github.com/omnara-ai/omnara/internal/crontrigger"
	"github.com/omnara-ai/omnara/internal/eventwebhook"
	"github.com/omnara-ai/omnara/internal/harness/kernel"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	workerpkg "github.com/omnara-ai/omnara/internal/harness/worker"
	integrationruntime "github.com/omnara-ai/omnara/internal/integration"
	"github.com/omnara-ai/omnara/internal/integration/discord"
	"github.com/omnara-ai/omnara/internal/integration/github"
	"github.com/omnara-ai/omnara/internal/integration/slack"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/machinepool"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprice"
	"github.com/omnara-ai/omnara/internal/modelprovider"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/otelexport"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/redistore"
	"github.com/omnara-ai/omnara/internal/sigv4"
	"github.com/omnara-ai/omnara/internal/skills"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/webaccess"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

const (
	integrationHTTPClientTimeout  = 5 * time.Minute
	cronTriggerFireInterval       = 30 * time.Second
	skillArchiveCleanupInterval   = time.Minute
	modelPriceReloadInterval      = time.Minute
	workerCapacityPerDBConnection = 8
)

func main() {
	log := slog.New(logpkg.NewJSONHandler(os.Stdout, nil))

	cfg, err := config.Load()
	if err != nil {
		log.Error("load config", "error", err)
		os.Exit(1)
	}
	if err := cfg.ValidateWorker(); err != nil {
		log.Error("validate worker config", "error", err)
		os.Exit(1)
	}
	if err := tools.ValidateToolImplementationRegistry(); err != nil {
		log.Error("validate tool implementation registry", "error", err)
		os.Exit(1)
	}

	metricSet := metrics.New()
	db, err := storage.Open(
		context.Background(),
		cfg.DatabaseURL,
		storage.WithDefaultMaxConns(workerDatabaseMaxConns(cfg.WorkerCapacity)),
		storage.WithDefaultApplicationName("omnara-worker"),
		storage.WithQueryTracer(metrics.NewDBRecorder(metricSet, metrics.SubsystemDB)),
	)
	if err != nil {
		log.Error("open database", "error", err)
		os.Exit(1)
	}
	defer db.Close()
	metricSet.MustRegister(metrics.NewDBPoolCollector(db))

	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	signalCtx, cancelOnSignal := context.WithCancel(context.Background())
	defer cancelOnSignal()
	ctx, cancel := context.WithCancel(signalCtx)
	defer cancel()
	executionCtx, abortExecutions := cancelAfterDone(ctx, cfg.WorkerDrainTimeout)
	defer abortExecutions()
	go cancelOnSignals(signals, cancelOnSignal, abortExecutions)

	redisClient, err := redistore.Connect(cfg.RedisURL)
	if err != nil {
		log.Error("connect redis", "error", err)
		os.Exit(1)
	}
	defer func() { _ = redisClient.Close() }()
	redisBus, err := notifications.NewRedisBus(redisClient, log)
	if err != nil {
		log.Error("create redis bus", "error", err)
		os.Exit(1)
	}
	presenceStore, err := notifications.NewRedisPresenceStore(redisClient)
	if err != nil {
		log.Error("create redis presence store", "error", err)
		os.Exit(1)
	}
	publisher, err := notifications.NewRoutedPublisher(
		notifications.RoutedPublisherPorts{
			DaemonWakeups:     redisBus,
			AgentEventWakeups: redisBus,
			ToolCallUpdates:   redisBus,
			WorkerControls:    redisBus,
		},
		presenceStore,
		log,
		metrics.NewNotificationRecorder(metricSet),
	)
	if err != nil {
		log.Error("create notification publisher", "error", err)
		os.Exit(1)
	}
	defer publisher.Close()
	secretKeyWrapper, err := cfg.SecretKeyWrapper()
	if err != nil {
		log.Error("configure secret encryption", "error", err)
		os.Exit(1)
	}
	modelPrices, err := modelprice.New()
	if err != nil {
		log.Error("load model prices", "error", err)
		os.Exit(1)
	}
	storeOpts := []storage.Option{
		storage.WithPostCommitPublisher(publisher),
		storage.WithSecretKeyWrapper(secretKeyWrapper),
		storage.WithMachinePoolProviders(machinepool.DefaultCatalog()),
		storage.WithMemoryRecorder(metrics.NewMemoryRecorder(metricSet)),
		storage.WithEndpointAllowlist(cfg.EndpointAllowlist),
		storage.WithModelCostEstimator(modelPrices),
	}
	if cfg.BlobS3Bucket != "" {
		blobs, err := blobstore.NewS3Store(context.Background(), cfg.BlobStoreS3Config())
		if err != nil {
			log.Error("configure blob store", "error", err)
			os.Exit(1)
		}
		storeOpts = append(storeOpts, storage.WithBlobStore(blobs))
	}
	memoryFS, err := memorystore.OpenFilesystem(cfg.MemoryDir)
	if err != nil {
		log.Error("configure memory storage", "error", err)
		os.Exit(1)
	}
	defer func() { _ = memoryFS.Close() }()
	storeOpts = append(storeOpts, storage.WithMemoryFilesystem(memoryFS))
	if err := errors.Join(tools.CheckFileSearchSupport(ctx), tools.CheckScriptEditSupport(ctx)); err != nil {
		logent.WorkerFileToolsUnavailable(logpkg.WithLogger(ctx, log), err)
	}
	store := storage.NewStore(db, storeOpts...)
	if err := loadStoredModelPrices(ctx, log, modelPrices, store.Models().ChangedModelPriceCatalog); err != nil {
		log.Error("read model prices", "error", err)
		os.Exit(1)
	}
	healthErr := metrics.Serve(
		ctx,
		log,
		cfg.WorkerMetricsAddr,
		metricSet,
		metrics.ReadyAll(db.Ping, redisClient.Ping),
	)
	httpRecorder := metrics.NewHTTPClientRecorder(metricSet, metrics.SubsystemHTTPClient)
	integrationHTTPClient := metrics.NewObservedHTTPClient(
		outboundhttp.NewPublicClient(
			outboundhttp.PublicClientOptions{Timeout: integrationHTTPClientTimeout},
		),
		httpRecorder,
	)
	mcpAuth, webFetcher := newOutboundClients(cfg)
	searchHTTPClient := metrics.NewObservedHTTPClient(
		outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{}),
		httpRecorder,
		metrics.WithHTTPClientPathLabel("/search"),
	)
	searchProvider := webaccess.ExaProvider{APIKey: cfg.ExaAPIKey, HTTPClient: searchHTTPClient}
	machinePoolManager := machinepool.NewManager(
		store.Execution(), store.Identity(), cfg.PublicAPIURL, cfg.DaemonDownloadURLs(), httpRecorder,
		cfg.EndpointAllowlist,
	)
	backgroundRunner, err := tools.NewBackgroundExecutionRunner(
		executionCtx,
		log,
		cfg.WorkerBackgroundToolCapacity,
		metricSet,
	)
	if err != nil {
		log.Error("configure background tool runner", "error", err)
		os.Exit(1)
	}
	skillSigningKey, err := cfg.SkillDownloadSigningKeyBytes()
	if err != nil {
		log.Error("decode skill download signing key", "error", err)
		os.Exit(1)
	}
	daemonInbox := notifications.NewDaemonInbox(redisBus, presenceStore)
	skillBroadcaster, err := skills.NewBroadcaster(
		daemonInbox,
		redisBus,
		machinePoolManager,
		skillSigningKey,
	)
	if err != nil {
		log.Error("configure skill broadcaster", "error", err)
		os.Exit(1)
	}
	sigV4CredentialCache, err := sigv4.NewCredentialCache()
	if err != nil {
		log.Error("configure SigV4 credential cache", "error", err)
		os.Exit(1)
	}
	safetyIdentifierKey, err := cfg.SafetyIdentifierKeyBytes()
	if err != nil {
		log.Error("decode safety identifier key", "error", err)
		os.Exit(1)
	}
	if safetyIdentifierKey == nil {
		log.Warn("OMNARA_SAFETY_IDENTIFIER_KEY is not set; model requests will not carry safety identifiers")
	}
	executor := workerpkg.AgentWorkExecutor(kernel.AgentExecutor{
		Store: store,
		OnModelFailure: integrationruntime.RuntimeFailureNotifier{
			Store: store, HTTPClient: integrationHTTPClient,
		}.Notify,
		ContextBuilder: modelcontext.Builder{
			Store:  modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
			Skills: store.Skills(),
		},
		ModelResolver: modelprovider.Resolver{
			Models:               store.Models(),
			Secrets:              store.Secrets(),
			HTTPRecorder:         httpRecorder,
			HTTPTransport:        modelprovider.NewHTTPTransport(cfg.AllowInsecureDev, cfg.EndpointAllowlist),
			SigV4CredentialCache: sigV4CredentialCache,
			OpenRouterAttribution: modelprovider.OpenRouterAttribution{
				SiteURL:       cfg.OpenRouterSiteURL,
				AppTitle:      cfg.OpenRouterAppTitle,
				AppCategories: cfg.OpenRouterAppCategories,
			},
		},
		DeferMCPSessions:     cfg.DeferMCPSessions,
		MCP:                  mcp.New(mcp.Options{HTTPClient: mcpAuth.EndpointHTTPClient}),
		MCPAuthHTTPClient:    mcpAuth.HTTPClient,
		SigV4CredentialCache: sigV4CredentialCache,
		SafetyIdentifierKey:  safetyIdentifierKey,
		ToolExecutor: tools.Executor{
			Store:                 store,
			Skills:                store.Skills(),
			IntegrationHTTPClient: integrationHTTPClient,
			WebSearch:             searchProvider,
			WebFetcher:            webFetcher,
			MachinePoolManager:    machinePoolManager,
			BackgroundRunner:      backgroundRunner,
			SkillBroadcaster:      skillBroadcaster,
			Log:                   log,
		},
		StreamPublisher: redisBus,
		StreamLog:       log,
	})
	kernelWorker := workerpkg.NewWorker(store.Execution(), executor, workerpkg.Options{
		Metrics:           metrics.NewWorkerRecorder(metricSet),
		ModelCallMetrics:  metrics.NewModelCallRecorder(metricSet),
		Log:               log,
		Capacity:          cfg.WorkerCapacity,
		ClaimConcurrency:  cfg.WorkerClaimConcurrency,
		AsyncToolCapacity: cfg.WorkerAsyncToolCapacity,
		ControlSubscriber: redisBus,
	})
	workerErr := make(chan error, 1)
	go func() {
		workerErr <- kernelWorker.Run(executionCtx, ctx.Done())
	}()
	cronTriggerService := crontrigger.NewService(store.Execution(), machinePoolManager, log)
	cronTriggerDone := make(chan struct{})
	go func() {
		defer close(cronTriggerDone)
		runCronTriggerFireLoop(ctx, log, cronTriggerService, cronTriggerFireInterval)
	}()
	archiveCleanupDone := make(chan struct{})
	go func() {
		defer close(archiveCleanupDone)
		runBatchLoop(ctx, skillArchiveCleanupInterval, func() bool {
			batchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			full, err := store.Skills().RetryArchiveDeletes(batchCtx)
			if err != nil && ctx.Err() == nil {
				log.WarnContext(ctx, "retry skill archive cleanup", "error", err)
			}
			return full
		})
	}()
	modelPricesDone := make(chan struct{})
	go func() {
		defer close(modelPricesDone)
		runBatchLoop(ctx, modelPriceReloadInterval, func() bool {
			err := loadStoredModelPrices(ctx, log, modelPrices, store.Models().ChangedModelPriceCatalog)
			if err != nil && ctx.Err() == nil {
				log.Error("read model prices", "error", err)
			}
			return false
		})
	}()
	discordRuntime := integrationruntime.DiscordRuntime{
		Capacity:      cfg.WorkerDiscordCapacity,
		Metrics:       metrics.NewDiscordRuntimeRecorder(metricSet),
		IntakeMetrics: metrics.NewIntegrationInboxIntakeRecorder(metricSet),
		Integrations:  store.Integrations(),
		Secrets:       store.Secrets(),
		Redis:         redisClient,
		HTTPClient:    integrationHTTPClient,
		Log:           log,
	}
	discordDone := make(chan struct{})
	var discordRunErr error
	go func() {
		defer close(discordDone)
		discordRunErr = discordRuntime.Run(ctx)
		if discordRunErr != nil {
			cancel()
		}
	}()
	integrationRouter := integrationruntime.NewIntegrationRouter(store.Execution(), store.Integrations())
	slackProvider := integrationruntime.NewSlackIntegrationInboxProvider(
		slack.OAuthConfig{HTTPClient: integrationHTTPClient},
		store.Secrets(),
		store.Integrations(),
		store.Execution(),
	)
	discordProvider := integrationruntime.NewDiscordIntegrationInboxProvider(
		discord.Config{HTTPClient: integrationHTTPClient},
		store.Secrets(),
		store.Integrations(),
	)
	integrationProviders := map[integrationdefinition.Provider]integrationruntime.IntegrationInboxProvider{
		integrationdefinition.ProviderSlack:   slackProvider,
		integrationdefinition.ProviderDiscord: discordProvider,
		integrationdefinition.ProviderGitHub: integrationruntime.NewGitHubIntegrationInboxProvider(
			github.Config{HTTPClient: integrationHTTPClient}, store.Secrets(), store.Integrations(),
		),
	}
	chatLauncher := integrationruntime.NewChatIntegrationLauncher(
		store.Integrations(),
		store.Execution(),
		integrationProviders,
	)
	integrationLaunchers := integrationruntime.NewIntegrationLaunchWorkflow(
		integrationRouter,
		map[integrationdefinition.Kind]integrationruntime.IntegrationLauncher{
			integrationdefinition.SlackThread:   chatLauncher.Decide,
			integrationdefinition.DiscordThread: chatLauncher.Decide,
			integrationdefinition.GitHubPR:      integrationruntime.GitHubIntegrationLauncher,
		},
		integrationProviders,
	)
	integrationLaunchers.Log = log
	integrationConsumer := integrationruntime.NewIntegrationInboxConsumer(
		integrationRouter,
		store.Integrations(),
		store.Artifacts(),
		integrationProviders,
		integrationruntime.InteractionPresenter{Store: store, HTTPClient: integrationHTTPClient, Log: log},
		integrationLaunchers,
		integrationruntime.WithIntegrationStateHandlers(
			map[integrationdefinition.Kind]integrationruntime.IntegrationStateHandler{
				integrationdefinition.SlackThread:   chatLauncher.HandleState,
				integrationdefinition.DiscordThread: chatLauncher.HandleState,
			},
		),
		integrationruntime.WithIntegrationScheduledHandlers(
			map[integrationdefinition.Kind]integrationruntime.IntegrationScheduledHandler{
				integrationdefinition.SlackThread: integrationruntime.NewThreadIntegrationScheduledHandler(
					integrationRouter, store.Integrations(), slackProvider,
				).Handle,
				integrationdefinition.DiscordThread: integrationruntime.NewThreadIntegrationScheduledHandler(
					integrationRouter, store.Integrations(), discordProvider,
				).Handle,
			},
		),
	)
	integrationConsumer.Log = log
	integrationWorker := integrationruntime.NewIntegrationInboxWorker(
		store.Integrations(),
		integrationConsumer,
		integrationruntime.IntegrationInboxWorkerOptions{
			Log: log, MachinePools: machinePoolManager, Capacity: cfg.WorkerInboxCapacity,
			Metrics: metrics.NewIntegrationInboxRecorder(metricSet),
		},
	)
	integrationsDone := make(chan struct{})
	var integrationsRunErr error
	go func() {
		defer close(integrationsDone)
		integrationsRunErr = integrationWorker.Run(ctx)
		if integrationsRunErr != nil {
			cancel()
		}
	}()

	eventWebhooks := eventwebhook.New(
		store.Execution(), log, cfg.WorkerEventWebhookConcurrency, cfg.EventWebhookPerOrgConcurrency,
		metrics.NewEventWebhookRecorder(metricSet), httpRecorder,
		cfg.EndpointAllowlist,
	)
	eventWebhookDone := make(chan struct{})
	go func() {
		defer close(eventWebhookDone)
		eventWebhooks.Run(ctx)
	}()

	otelExports := otelexport.New(
		store.Execution(), log, metrics.NewOtelExportRecorder(metricSet), httpRecorder, cfg.EndpointAllowlist)
	otelExportDone := make(chan struct{})
	go func() {
		defer close(otelExportDone)
		otelExports.Run(ctx)
	}()

	exitCode := 0
	select {
	case err := <-workerErr:
		cancel()
		<-healthErr
		if err != nil && !errors.Is(err, context.Canceled) && signalCtx.Err() == nil {
			log.Error("kernel worker failed", "error", err)
			exitCode = 1
		}
	case err := <-healthErr:
		cancel()
		workerRunErr := <-workerErr
		if err != nil {
			log.Error("worker health and metrics server failed", "error", err)
			exitCode = 1
		} else if workerRunErr != nil && !errors.Is(workerRunErr, context.Canceled) && signalCtx.Err() == nil {
			log.Error("kernel worker failed", "error", workerRunErr)
			exitCode = 1
		}
	case <-signalCtx.Done():
		cancel()
		<-healthErr
		<-workerErr
	}
	<-cronTriggerDone
	<-archiveCleanupDone
	<-modelPricesDone
	<-discordDone
	if discordRunErr != nil && signalCtx.Err() == nil {
		log.Error("Discord runtime failed", "error", discordRunErr)
		exitCode = 1
	}
	<-integrationsDone
	if integrationsRunErr != nil && signalCtx.Err() == nil {
		log.Error("integration inbox worker failed", "error", integrationsRunErr)
		exitCode = 1
	}
	<-eventWebhookDone
	<-otelExportDone
	backgroundRunner.Shutdown()
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func newOutboundClients(cfg config.Config) (mcp.AuthOptions, *webaccess.Fetcher) {
	return mcp.NewAuthOptions(cfg.AllowInsecureDev, cfg.EndpointAllowlist), webaccess.NewFetcher(
		webaccess.FetcherOptions{AllowLoopback: cfg.AllowInsecureDev, Allowlist: cfg.WebFetchAllowlist},
	)
}

func cancelAfterDone(parent context.Context, delay time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stopWaiting := context.AfterFunc(parent, func() { time.AfterFunc(delay, cancel) })
	return ctx, func() {
		stopWaiting()
		cancel()
	}
}

func cancelOnSignals(signals <-chan os.Signal, cancels ...context.CancelFunc) {
	for _, cancel := range cancels {
		<-signals
		cancel()
	}
}

func workerDatabaseMaxConns(capacity int) int32 {
	maxConns := max(storage.DefaultMaxConns, 1+(capacity-1)/workerCapacityPerDBConnection)
	return int32(min(math.MaxInt32, maxConns))
}

func loadStoredModelPrices(
	ctx context.Context,
	log *slog.Logger,
	prices *modelprice.Pricer,
	read func(context.Context, string) ([]byte, error),
) error {
	data, err := read(ctx, prices.Version())
	if err != nil || data == nil {
		return err
	}
	if err := prices.Load(data); err != nil {
		log.Error("load model prices", "error", err)
		return nil
	}
	log.Info("loaded model prices", "version", prices.Version())
	return nil
}

func runBatchLoop(ctx context.Context, interval time.Duration, tick func() (batchFull bool)) {
	for {
		batchFull := tick()
		if ctx.Err() != nil {
			return
		}
		if batchFull {
			continue
		}
		timer := time.NewTimer(jitteredFireDelay(interval))
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-timer.C:
		}
	}
}

func runCronTriggerFireLoop(
	ctx context.Context,
	log *slog.Logger,
	service *crontrigger.Service,
	interval time.Duration,
) {
	runBatchLoop(ctx, interval, func() bool {
		stats, err := runCronTriggerFireTick(ctx, log, service)
		if err != nil && ctx.Err() == nil {
			log.Error("fire due cron triggers", "error", err)
		} else if stats.Claimed > 0 || stats.Disabled > 0 || stats.ScheduledInputs > 0 {
			log.Info(
				"fired due cron triggers",
				"claimed", stats.Claimed,
				"launched", stats.Launched,
				"queued", stats.Queued,
				"inputs", stats.Inputs,
				"disabled", stats.Disabled,
				"failures", stats.Failures,
				"scheduled_inputs", stats.ScheduledInputs,
			)
		}
		return stats.Claimed == crontrigger.FireBatchSize
	})
}

func runCronTriggerFireTick(
	ctx context.Context,
	log *slog.Logger,
	service *crontrigger.Service,
) (stats crontrigger.FireStats, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("cron trigger fire tick panicked: %v", recovered)
			log.Error(
				"cron trigger fire tick panicked",
				"error", recovered,
				"stack", string(debug.Stack()),
			)
		}
	}()
	return service.FireDueTriggers(ctx)
}

func jitteredFireDelay(interval time.Duration) time.Duration {
	spread := interval / 10
	if spread <= 0 {
		return interval
	}
	return interval - spread + time.Duration(rand.Int64N(int64(2*spread)+1))
}
