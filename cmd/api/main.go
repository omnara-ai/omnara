package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/frontend/apps/web"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/config"
	"github.com/omnara-ai/omnara/internal/email"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/httpapi"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/machinepool"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/mcpregistry"
	"github.com/omnara-ai/omnara/internal/modelprovider"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/redistore"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/sigv4"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/webaccess"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

const (
	serverIdleTimeout                 = 180 * time.Second
	outboundHTTPClientTimeout         = 30 * time.Second
	apiRateLimitRedisTimeout          = 100 * time.Millisecond
	programToolIntegrationHTTPTimeout = 5 * time.Minute
	defaultReconciliationPlan         = "plan"
	defaultReconciliationApply        = "apply"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log := slog.New(logpkg.NewJSONHandler(os.Stdout, nil))
		log.Error("load config", "error", err)
		os.Exit(1)
	}
	if len(os.Args) > 1 {
		if err := runDefaultReconciliation(context.Background(), cfg, os.Args[1:], os.Stdout); err != nil {
			log := slog.New(logpkg.NewJSONHandler(os.Stdout, nil))
			log.Error("run command", "error", err)
			os.Exit(1)
		}
		return
	}
	if err := cfg.ValidateAPI(); err != nil {
		log := slog.New(logpkg.NewJSONHandler(os.Stdout, nil))
		log.Error("validate api config", "error", err)
		os.Exit(1)
	}

	level, err := parseLogLevel(cfg.LogLevel)
	if err != nil {
		log := slog.New(logpkg.NewJSONHandler(os.Stdout, nil))
		log.Error("parse log level", "error", err)
		os.Exit(1)
	}
	log := slog.New(logpkg.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	if _, err := toolcatalog.Default(); err != nil {
		log.Error("validate tool catalog", "error", err)
		os.Exit(1)
	}

	metricSet := metrics.New()
	db, err := storage.Open(
		context.Background(),
		cfg.DatabaseURL,
		storage.WithDefaultApplicationName("omnara-api"),
		storage.WithQueryTracer(metrics.NewDBRecorder(metricSet, metrics.SubsystemDB)),
	)
	if err != nil {
		log.Error("open database", "error", err)
		os.Exit(1)
	}
	defer db.Close()
	metricSet.MustRegister(metrics.NewDBPoolCollector(db))

	redisClient, err := redistore.Connect(cfg.RedisURL)
	if err != nil {
		log.Error("connect redis", "error", err)
		os.Exit(1)
	}
	defer func() { _ = redisClient.Close() }()
	rateLimitRedisClient, err := redistore.NewWithTimeout(cfg.RedisURL, apiRateLimitRedisTimeout)
	if err != nil {
		log.Error("create rate limit redis client", "error", err)
		os.Exit(1)
	}
	defer func() { _ = rateLimitRedisClient.Close() }()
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
	daemonRecorder := metrics.NewDaemonRecorder(metricSet)
	httpRecorder := metrics.NewHTTPClientRecorder(metricSet, metrics.SubsystemHTTPClient)
	publisher, err := notifications.NewRoutedPublisher(
		notifications.RoutedPublisherPorts{
			DaemonWakeups:       redisBus,
			AgentEventWakeups:   redisBus,
			ToolCallUpdates:     redisBus,
			WorkerControls:      redisBus,
			EventWebhookWakeups: redisBus,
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
	storeOpts := []storage.Option{
		storage.WithPostCommitPublisher(publisher),
		storage.WithSecretKeyWrapper(secretKeyWrapper),
		storage.WithMachinePoolProviders(machinepool.DefaultCatalog()),
		storage.WithEndpointAllowlist(cfg.EndpointAllowlist),
	}
	blobs, err := blobstore.NewS3Store(context.Background(), cfg.BlobStoreS3Config())
	if err != nil {
		log.Error("configure blob store", "error", err)
		os.Exit(1)
	}
	storeOpts = append(storeOpts, storage.WithBlobStore(blobs))
	memoryFS, err := memorystore.OpenFilesystem(cfg.MemoryDir)
	if err != nil {
		log.Error("configure memory storage", "error", err)
		os.Exit(1)
	}
	defer func() { _ = memoryFS.Close() }()
	storeOpts = append(storeOpts, storage.WithMemoryFilesystem(memoryFS))
	if err := tools.CheckFileSearchSupport(context.Background()); err != nil {
		logent.APIFileToolsUnavailable(logpkg.WithLogger(context.Background(), log), err)
	}
	store := storage.NewStore(db, storeOpts...)
	if err := bootstrapAuthConnectors(context.Background(), store, cfg); err != nil {
		log.Error("bootstrap auth connectors", "error", err)
		os.Exit(1)
	}
	replicaID := uuid.New()

	machinePoolManager := machinepool.NewManager(
		store.Execution(), store.Identity(), cfg.PublicAPIURL, cfg.DaemonDownloadURLs(), httpRecorder,
		cfg.EndpointAllowlist,
	)
	for _, defaultPoolTemplate := range cfg.DefaultMachinePools {
		if err := machinePoolManager.ValidateDefaultMachinePool(defaultPoolTemplate); err != nil {
			log.Error("validate default machine pool", "error", err)
			os.Exit(1)
		}
	}
	apiOpts, err := apiOptions(
		cfg,
		metricSet,
		daemonRecorder,
		httpRecorder,
		machinePoolManager,
		redisClient,
		rateLimitRedisClient,
		redisBus,
		presenceStore,
		replicaID,
		secretKeyWrapper,
	)
	if err != nil {
		log.Error("configure api options", "error", err)
		os.Exit(1)
	}
	mcpRegistry, err := mcpregistry.LoadSnapshot(cfg.MCPRegistrySnapshotPath)
	if err != nil {
		log.Warn(
			"mcp registry snapshot unavailable; server search will fail",
			"path", cfg.MCPRegistrySnapshotPath,
			"error", err,
		)
	} else {
		log.Info(
			"loaded mcp registry snapshot",
			"path", cfg.MCPRegistrySnapshotPath,
			"servers", mcpRegistry.Len(),
			"generated_at", mcpRegistry.GeneratedAt(),
		)
		apiOpts = append(apiOpts, httpapi.WithMCPRegistry(mcpRegistry))
	}
	backgroundCtx, cancelBackground := context.WithCancel(context.Background())
	defer cancelBackground()
	backgroundRunner, err := tools.NewBackgroundExecutionRunner(
		backgroundCtx, log, cfg.WorkerBackgroundToolCapacity, metricSet,
	)
	if err != nil {
		log.Error("configure background tool runner", "error", err)
		os.Exit(1)
	}
	programTools, err := programToolExecutor(cfg, store, httpRecorder, backgroundRunner, log)
	if err != nil {
		log.Error("configure program tool executor", "error", err)
		os.Exit(1)
	}
	apiOpts = append(apiOpts, httpapi.WithProgramToolExecutor(programTools),
		httpapi.WithProgramToolCapacity(cfg.APIProgramToolCapacity),
		httpapi.WithProgramToolPendingLimit(cfg.APIProgramToolPendingLimit),
		httpapi.WithProgramToolCallMetrics(metricSet))
	apiServer, err := httpapi.New(log, store, apiOpts...)
	if err != nil {
		log.Error("create api server", "error", err)
		os.Exit(1)
	}
	server := &http.Server{
		Addr:              cfg.APIAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       serverIdleTimeout,
	}

	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(signalCtx)
	defer cancel()
	metricsErr := metrics.Serve(ctx, log, cfg.APIMetricsAddr, metricSet, metrics.ReadyAll(db.Ping, redisClient.Ping))

	serverErr := make(chan error, 1)
	go func() {
		log.Info("api listening", "addr", cfg.APIAddr)
		err := server.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serverErr <- err
	}()

	exitCode := 0
	metricsDrained := false
	select {
	case <-signalCtx.Done():
	case err := <-serverErr:
		if err != nil {
			log.Error("api failed", "error", err)
			exitCode = 1
		}
	case err := <-metricsErr:
		metricsDrained = true
		if err != nil {
			log.Error("api metrics server failed", "error", err)
			exitCode = 1
		}
	}
	cancel()
	apiServer.Close()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Error("api shutdown failed", "error", err)
		exitCode = 1
	}
	backgroundRunner.Shutdown()
	if !metricsDrained {
		<-metricsErr
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func parseDefaultReconciliationMode(args []string) (string, error) {
	if len(args) != 2 || args[0] != "reconcile-defaults" {
		return "", errors.New("usage: omnara-api reconcile-defaults plan|apply")
	}
	switch args[1] {
	case defaultReconciliationPlan, defaultReconciliationApply:
		return args[1], nil
	default:
		return "", errors.New("usage: omnara-api reconcile-defaults plan|apply")
	}
}

func runDefaultReconciliation(
	ctx context.Context,
	cfg config.Config,
	args []string,
	output io.Writer,
) error {
	mode, err := parseDefaultReconciliationMode(args)
	if err != nil {
		return err
	}
	if cfg.DatabaseURL == "" {
		return errors.New("OMNARA_DATABASE_URL is required")
	}
	if len(cfg.DefaultMachinePools) == 0 && cfg.DefaultModelProvider == nil {
		return errors.New("no default templates are configured")
	}
	db, err := storage.Open(
		ctx,
		cfg.DatabaseURL,
		storage.WithDefaultApplicationName("omnara-api-reconcile-defaults"),
	)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	store := storage.NewStore(
		db,
		storage.WithMachinePoolProviders(machinepool.DefaultCatalog()),
		storage.WithEndpointAllowlist(cfg.EndpointAllowlist),
	)
	result, reconcileErr := store.Organizations().ReconcileDefaults(ctx, orglifecycle.ReconcileDefaultsInput{
		Apply:                mode == defaultReconciliationApply,
		DefaultMachinePools:  cfg.DefaultMachinePools,
		DefaultModelProvider: cfg.DefaultModelProvider,
	})
	if err := writeDefaultReconciliationResult(output, mode, result); err != nil {
		return err
	}
	if reconcileErr != nil {
		return reconcileErr
	}
	return nil
}

func writeDefaultReconciliationResult(
	output io.Writer,
	mode string,
	result orglifecycle.ReconcileDefaultsResult,
) error {
	if err := writeDefaultReconciliationLines(output, mode, "change", result.Changes); err != nil {
		return err
	}
	if err := writeDefaultReconciliationLines(output, mode, "warning", result.Warnings); err != nil {
		return err
	}
	_, err := fmt.Fprintf(output, "%s: changes=%d warnings=%d\n", mode, len(result.Changes), len(result.Warnings))
	return err
}

func writeDefaultReconciliationLines(output io.Writer, mode, kind string, lines []string) error {
	orgs := make(map[string]int)
	for _, line := range lines {
		orgs[line]++
	}
	for _, line := range slices.Sorted(maps.Keys(orgs)) {
		if _, err := fmt.Fprintf(output, "%s: %s: %s (orgs=%d)\n", mode, kind, line, orgs[line]); err != nil {
			return err
		}
	}
	return nil
}

func bootstrapAuthConnectors(ctx context.Context, store *storage.Store, cfg config.Config) error {
	activeSlugs := make([]string, 0, len(cfg.AuthConnectors))
	for _, connector := range cfg.AuthConnectors {
		connector = connector.Normalized()
		input := identitystore.CreateAuthConnectorInput{
			Slug:             connector.Slug,
			Kind:             connector.Kind,
			DisplayName:      connector.DisplayName,
			Issuer:           connector.Issuer,
			AuthorizationURL: connector.AuthorizationURL,
			TokenURL:         connector.TokenURL,
			UserinfoURL:      connector.UserinfoURL,
			ClientID:         connector.ClientID,
			ClientSecret:     connector.ClientSecret,
			Scopes:           connector.Scopes,
			EmailTrustPolicy: connector.EmailTrustPolicy,
			Enabled:          connector.EnabledValue(),
		}
		if _, err := store.Identity().UpsertAuthConnector(ctx, input); err != nil {
			return err
		}
		activeSlugs = append(activeSlugs, input.Slug)
	}
	if _, err := store.Identity().DisableUnlistedAuthConnectors(ctx, activeSlugs); err != nil {
		return err
	}
	return nil
}

func webAssets(cfg config.Config) (fs.FS, bool, error) {
	switch cfg.EffectiveWebServing() {
	case config.WebServingDisabled:
		return nil, false, nil
	case config.WebServingEmbedded:
		assets := web.Dist()
		if err := requireWebIndex(assets, "embedded web assets"); err != nil {
			return nil, false, err
		}
		return assets, true, nil
	default:
		return nil, false, fmt.Errorf("OMNARA_WEB_SERVING must be embedded or disabled")
	}
}

func requireWebIndex(assets fs.FS, label string) error {
	info, err := fs.Stat(assets, "index.html")
	if err != nil {
		return fmt.Errorf("%s must contain index.html: %w", label, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s index.html must be a file", label)
	}
	return nil
}

func programToolExecutor(
	cfg config.Config,
	store *storage.Store,
	httpRecorder *metrics.HTTPClientRecorder,
	backgroundRunner tools.BackgroundRunner,
	log *slog.Logger,
) (tools.Executor, error) {
	sigV4CredentialCache, err := sigv4.NewCredentialCache()
	if err != nil {
		return tools.Executor{}, fmt.Errorf("configure SigV4 credential cache: %w", err)
	}
	mcpAuth := mcp.NewAuthOptions(cfg.AllowInsecureDev, cfg.EndpointAllowlist)
	return tools.Executor{
		Store:  store,
		Skills: store.Skills(),
		MCP:    mcp.New(mcp.Options{HTTPClient: mcpAuth.EndpointHTTPClient}),
		IntegrationHTTPClient: metrics.NewObservedHTTPClient(
			outboundhttp.NewPublicClient(
				outboundhttp.PublicClientOptions{Timeout: programToolIntegrationHTTPTimeout},
			),
			httpRecorder,
		),
		MCPAuthHTTPClient:    mcpAuth.HTTPClient,
		SigV4CredentialCache: sigV4CredentialCache,
		WebSearch: webaccess.ExaProvider{
			APIKey: cfg.ExaAPIKey,
			HTTPClient: metrics.NewObservedHTTPClient(
				outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{}),
				httpRecorder,
				metrics.WithHTTPClientPathLabel("/search"),
			),
		},
		WebFetcher: webaccess.NewFetcher(
			webaccess.FetcherOptions{AllowLoopback: cfg.AllowInsecureDev, Allowlist: cfg.WebFetchAllowlist},
		),
		BackgroundRunner: backgroundRunner,
		Log:              log,
	}, nil
}

func apiOptions(
	cfg config.Config,
	metricSet *metrics.Set,
	daemonRecorder *metrics.DaemonRecorder,
	httpRecorder *metrics.HTTPClientRecorder,
	machinePoolManager *machinepool.Manager,
	redisClient *redistore.Client,
	rateLimitRedisClient *redistore.Client,
	redisBus *notifications.RedisBus,
	presence notifications.DaemonPresenceStore,
	replicaID uuid.UUID,
	secretKeyWrapper secrets.KeyWrapper,
) ([]httpapi.Option, error) {
	operatorHTTPClient := metrics.NewObservedHTTPClient(
		&http.Client{Timeout: outboundHTTPClientTimeout},
		httpRecorder,
	)
	publicClient := outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{Timeout: outboundHTTPClientTimeout})
	publicServiceHTTPClient := metrics.NewObservedHTTPClient(publicClient, httpRecorder)
	metadataHTTPClient := metrics.NewObservedHTTPClient(
		publicClient, httpRecorder, metrics.WithHTTPClientHostLabel("oauth_client_metadata"),
	)
	assets, serveWeb, err := webAssets(cfg)
	if err != nil {
		return nil, err
	}
	opts := []httpapi.Option{
		httpapi.WithHTTPRecorder(metrics.NewHTTPRecorder(metricSet, metrics.SubsystemAPI)),
		httpapi.WithHistoryMetrics(metricSet),
		httpapi.WithAPIRequestRecorder(metrics.NewAPIRequestRecorder(metricSet)),
		httpapi.WithAgentStreamRecorder(metrics.NewAgentStreamRecorder(metricSet)),
		httpapi.WithIntegrationInboxIntakeRecorder(metrics.NewIntegrationInboxIntakeRecorder(metricSet)),
		httpapi.WithDaemonRecorder(daemonRecorder),
		httpapi.WithDaemonNotifications(redisBus, presence, replicaID),
		httpapi.WithDaemonReplyPublisher(redisBus),
		httpapi.WithAgentEventWakeupSubscriber(redisBus),
		httpapi.WithAgentToolCallUpdateSubscriber(redisBus),
		httpapi.WithAgentStreamDeltaSubscriber(redisBus),
		httpapi.WithSecretKeyWrapper(secretKeyWrapper),
		httpapi.WithDefaultMachinePools(cfg.DefaultMachinePools),
		httpapi.WithDefaultModelProvider(cfg.DefaultModelProvider),
		httpapi.WithModelLimitsCatalog(modelprovider.NewLimitsCatalog()),
		httpapi.WithEndpointAllowlist(cfg.EndpointAllowlist),
		httpapi.WithHostedCredentialProvisioner(modelprovider.HTTPHostedCredentialProvisioner{
			BaseURL:    cfg.HostedAPIURL,
			Token:      cfg.HostedAPIToken,
			HTTPClient: operatorHTTPClient,
		}),
		httpapi.WithMachinePoolManager(machinePoolManager),
		httpapi.WithDaemonReleaseURL(cfg.DaemonReleaseURL),
		httpapi.WithDaemonSocketFallbackDrainTiming(
			cfg.DaemonSocketFallbackDrainInterval,
			cfg.DaemonSocketFallbackDrainJitter,
		),
	}
	if serveWeb {
		opts = append(opts, httpapi.WithWebAssets(assets))
	}
	if cfg.DockerPoolsEnabled {
		opts = append(opts, httpapi.WithDockerPoolsEnabled())
	}
	if cfg.KubernetesPoolsEnabled {
		opts = append(opts, httpapi.WithKubernetesPoolsEnabled())
	}
	if cfg.AllowInsecureDev {
		opts = append(opts,
			httpapi.WithAgentConfigOptions(agentconfig.CompileOptions{AllowInsecureLocalMCPHTTP: true}),
			httpapi.WithAllowInsecureModelProviderEndpoints(),
			httpapi.WithAllowInsecureLocalHostBypass(),
		)
	}
	switch cfg.EmailDriver {
	case "console":
		opts = append(opts, httpapi.WithEmailSender(email.ConsoleSender{PublicURL: cfg.PublicURL}))
	case "smtp":
		opts = append(
			opts,
			httpapi.WithEmailSender(
				email.SMTPSender{
					Addr:       cfg.SMTPAddr,
					Username:   cfg.SMTPUsername,
					Password:   cfg.SMTPPassword,
					From:       cfg.EmailFrom,
					PublicURL:  cfg.PublicURL,
					RequireTLS: cfg.SMTPRequireTLS,
				},
			),
		)
	case "sendgrid":
		opts = append(
			opts,
			httpapi.WithEmailSender(
				email.SendGridSender{
					APIKey:     cfg.SendGridAPIKey,
					From:       cfg.EmailFrom,
					PublicURL:  cfg.PublicURL,
					HTTPClient: publicServiceHTTPClient,
				},
			),
		)
	}
	opts = append(opts, httpapi.WithPasswordAuthEnabled(cfg.AuthSignupEnabled, cfg.AuthPasswordResetEnabled))
	opts = append(opts, httpapi.WithAuthClientRateLimits(cfg.AuthClientRateLimits))
	if cfg.PublicURL != "" {
		opts = append(opts, httpapi.WithPublicURL(cfg.PublicURL))
		opts = append(opts, httpapi.WithPublicAPIURL(cfg.PublicAPIURL))
	}
	if cfg.BillingURL != "" {
		opts = append(opts, httpapi.WithBillingURL(cfg.BillingURL))
	}
	skillSigningKey, err := cfg.SkillDownloadSigningKeyBytes()
	if err != nil {
		return nil, err
	}
	opts = append(opts, httpapi.WithSkillDownloadSigningKey(skillSigningKey))
	opts = append(opts, httpapi.WithAuthHTTPClient(operatorHTTPClient))
	opts = append(opts, httpapi.WithOAuthClientMetadataHTTPClient(metadataHTTPClient))
	opts = append(opts, httpapi.WithSlackOAuth(httpapi.SlackOAuthConfig{HTTPClient: publicServiceHTTPClient}))
	opts = append(opts, httpapi.WithIntegrationHTTPClient(publicServiceHTTPClient))
	opts = append(opts, httpapi.WithRedisBackedAuth(redisClient))
	opts = append(opts, httpapi.WithAPIRateLimit(
		rateLimitRedisClient,
		cfg.APIRateLimitReadsPerHour,
		cfg.APIRateLimitWritesPerHour,
		cfg.APIRateLimitBurst,
	))
	opts = append(opts, httpapi.WithTrustedProxyCIDRs(cfg.TrustedProxyCIDRs))
	return opts, nil
}

func parseLogLevel(value string) (slog.Level, error) {
	switch strings.ToLower(value) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, errors.New("OMNARA_LOG_LEVEL must be debug, info, warn, or error")
	}
}
