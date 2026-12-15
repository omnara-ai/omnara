package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/defaultprovider"
	"github.com/omnara-ai/omnara/internal/errutil"
	integrationruntime "github.com/omnara-ai/omnara/internal/integration"
	"github.com/omnara-ai/omnara/internal/integration/github"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/machinepool"
	"github.com/omnara-ai/omnara/internal/modelprice"
	"github.com/omnara-ai/omnara/internal/modelprovider"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/observability/metrics"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

const (
	providerRuntimeDiscoveryInterval = 5 * time.Minute
	providerRuntimeRecheckInterval   = 30 * time.Second
	idleMachineReconcileInterval     = time.Minute
	deniedMachineReconcileInterval   = time.Hour
	memoryCleanupInterval            = time.Hour
	expiredDataCleanupInterval       = 5 * time.Minute
	deliveryCleanupInterval          = time.Minute
	idleAgentArchiveInterval         = time.Minute
	assistantUpdateInterval          = time.Minute
)

type Options struct {
	Log                  *slog.Logger
	Store                *storage.Store
	MachinePools         *machinepool.Manager
	Metrics              *metrics.Set
	Interval             time.Duration
	PublicURL            string
	GitHubHTTPClient     *http.Client
	DefaultModelProvider *defaultprovider.Runner
	ModelPrices          *modelprice.Source
	ModelResolver        *modelprovider.Resolver
	AgentConfigOptions   agentconfig.CompileOptions
}

// Run runs every maintenance job on its own schedule until ctx ends.
func Run(ctx context.Context, options Options) {
	log, interval, machinePools := options.Log, options.Interval, options.MachinePools
	execution := options.Store.Execution()
	integrations := options.Store.Integrations()
	runtimeRecorder := metrics.NewProviderRuntimeRecorder(options.Metrics)
	jobRecorder := metrics.NewJobRecorder(options.Metrics, metrics.SubsystemMaintenance)
	webhookRecorder := metrics.NewEventWebhookBacklogRecorder(options.Metrics)
	jobs := []maintenanceJob{
		{"reap_runtime_locks", interval, interval, reapRuntimeLocks(log, execution.ReapExpiredAgentRuntimeLocks)},
		{"expire_daemon_runtimes", interval, interval, expireDaemonRuntimes(log, execution.EndExpiredDaemonRuntimes)},
		{"expire_process_tools", interval, interval, expireProcessTools(log, execution.ExpireProcessToolCallsForAllProjects)},
		{"reap_program_tool_calls", interval, interval, reapProgramToolCalls(log, execution.ReapProgramToolCalls)},
		{"expire_custom_tools", interval, 0, expireCustomTools(log, execution.ExpireCustomToolCalls)},
		{"update_assistants", assistantUpdateInterval, interval,
			updateAssistants(log, options.updateAssistants)},
		{"delete_expired_webhook_deliveries", deliveryCleanupInterval, interval,
			deleteExpiredWebhookDeliveries(log, execution.DeleteExpiredEventWebhookDeliveries, webhookRecorder)},
		{"delete_expired_otel_export_deliveries", deliveryCleanupInterval, interval,
			deleteExpiredOtelExportDeliveries(
				log, execution.DeleteExpiredOtelExportDeliveries, metrics.NewOtelExportExpiryRecorder(options.Metrics))},
		{"cleanup_auth_state", expiredDataCleanupInterval, interval,
			cleanupAuthState(log, options.Store.Identity().CleanupInactiveAuthState)},
		{"cleanup_integration_states", expiredDataCleanupInterval, interval,
			cleanupIntegrationStates(log, integrations.CleanupIntegrationStates)},
		{"cleanup_completed_inbox", expiredDataCleanupInterval, interval,
			cleanupCompletedInbox(log, integrations.CleanupTerminalIntegrationInbox)},
		{"cleanup_deleted_inbox", expiredDataCleanupInterval, interval,
			cleanupDeletedInbox(log, integrations.CleanupDeletedIntegrationInbox)},
		{"cleanup_memory_files", memoryCleanupInterval, interval,
			cleanupMemoryFiles(log, options.Store.Memories().CleanupFiles)},
		{"provision_pool_machines", interval, interval, provisionPoolMachines(log, machinePools)},
		{"cleanup_pool_machines", interval, interval, cleanupPoolMachines(log, machinePools)},
		{"delete_idle_pool_machines", idleMachineReconcileInterval, interval,
			deleteIdlePoolMachines(log, machinePools.ReconcileIdleDeletion)},
		{"delete_denied_pool_machines", deniedMachineReconcileInterval, interval,
			deleteDeniedPoolMachines(log, machinePools)},
		{"archive_idle_agents", idleAgentArchiveInterval, interval,
			archiveIdleAgents(log, execution.ArchiveIdleAgents, machinePools.DeleteMachines)},
		{"discover_provider_runtimes", providerRuntimeDiscoveryInterval, interval, reconcileProviderRuntimes(
			log, runtimeRecorder, metrics.ProviderRuntimeOperationDiscovery,
			func(ctx context.Context) (machinepool.RuntimeReconciliationStats, error) {
				return machinePools.DiscoverProviderRuntimeMismatches(ctx, machinepool.RuntimeReconciliationConfig{})
			},
		)},
		{"confirm_provider_runtimes", providerRuntimeRecheckInterval, interval, reconcileProviderRuntimes(
			log, runtimeRecorder, metrics.ProviderRuntimeOperationConfirmation,
			func(ctx context.Context) (machinepool.RuntimeReconciliationStats, error) {
				return machinePools.ConfirmProviderRuntimeMismatches(ctx, machinepool.RuntimeReconciliationConfig{})
			},
		)},
		{executionHeadJob, executionHeadInterval, interval, sampleExecutionHeads(
			log, jobRecorder, execution.SampleExecutionHeads,
		)},
		{"sample_discord_demand", discordRuntimeMetricsInterval, interval, recordDiscordRuntimeDemand(
			log, integrations.CountUnclaimedDiscordIntegrations, metrics.NewDiscordRuntimeDemandRecorder(options.Metrics),
		)},
		{"sample_event_webhook_backlog", eventWebhookBacklogInterval, interval, recordEventWebhookBacklog(
			log, execution.SampleEventWebhookBacklog, webhookRecorder,
		)},
		{"sample_agent_backlog", agentBacklogInterval, interval, recordAgentBacklog(
			log, execution.SampleReadyAgentBacklog, metrics.NewAgentBacklogRecorder(options.Metrics),
		)},
		{modelCostMergeJob, interval, 0, mergeHourlyUsage(
			log, modelCostMergeJob, modelCostMergeBatch, options.Store.Identity().MergeHourlyModelCosts, jobRecorder,
		)},
		{"sample_model_cost_backlog", mergeBacklogInterval, interval, recordMergeBacklog(
			log, "model cost", options.Store.Identity().CountPendingModelCosts,
			metrics.NewModelCostBacklogRecorder(options.Metrics, mergeBacklogCeiling),
		)},
		{machineUsageMergeJob, interval, 0, mergeHourlyUsage(
			log, machineUsageMergeJob, machineUsageMergeHours, execution.MergeHourlyMachineUsage, jobRecorder,
		)},
		{"sample_machine_usage_backlog", mergeBacklogInterval, interval, recordMergeBacklog(
			log, "machine usage", execution.CountPendingMachineUsage,
			metrics.NewMachineUsageBacklogRecorder(options.Metrics, mergeBacklogCeiling),
		)},
		{"reconcile_github_checks", interval, interval, reconcileGitHubChecks(log, (&integrationruntime.GitHubCheckReconciler{
			Store: options.Store, GitHub: github.Config{HTTPClient: options.GitHubHTTPClient}, PublicURL: options.PublicURL,
		}).Reconcile, metrics.NewGitHubCheckRecorder(options.Metrics))},
	}
	if options.DefaultModelProvider != nil {
		jobs = append(jobs, maintenanceJob{
			"provision_default_model_provider", interval, interval,
			provisionDefaultModelProviders(log, options.DefaultModelProvider),
		})
	}
	if options.ModelResolver != nil {
		jobs = append(jobs, maintenanceJob{
			modelUsageRecoveryJob, interval, 0, recoverModelUsage(&modelUsageRecovery{
				log: log, list: execution.ListModelUsageRecoveries, lookupUsage: options.ModelResolver.LookupGenerationUsage,
				record: execution.RecordRecoveredModelCallUsage, now: time.Now,
			}),
		})
	}
	if options.ModelPrices != nil {
		models := options.Store.Models()
		jobs = append(jobs, maintenanceJob{
			"refresh_model_prices", modelPriceRefreshInterval, interval,
			refreshModelPrices(log, func(ctx context.Context) (string, int, error) {
				return options.ModelPrices.Refresh(ctx, models.ModelPriceCatalog, models.SaveModelPriceCatalog)
			}),
		})
	}
	runMaintenanceJobs(ctx, interval, jobRecorder, jobs)
}

type maintenanceJob struct {
	name      string
	interval  time.Duration
	moreDelay time.Duration
	run       func(context.Context) maintenanceResult
}

type maintenanceResult struct {
	worked         bool
	more           bool
	err            error
	retryScheduled bool
}

func runMaintenanceJobs(
	ctx context.Context,
	busyInterval time.Duration,
	recorder *metrics.JobRecorder,
	jobs []maintenanceJob,
) {
	var running sync.WaitGroup
	for _, job := range jobs {
		running.Go(func() { runMaintenanceJob(ctx, busyInterval, recorder, job) })
	}
	running.Wait()
}

func runMaintenanceJob(
	ctx context.Context,
	busyInterval time.Duration,
	recorder *metrics.JobRecorder,
	job maintenanceJob,
) {
	retry := busyInterval
	for ctx.Err() == nil {
		delay := jitteredMaintenanceDelay(job.interval)
		result := runMaintenanceJobOnce(ctx, recorder, job)
		if result.err != nil && !result.retryScheduled {
			delay, retry = min(delay, jitteredMaintenanceDelay(retry)), min(2*retry, job.interval)
		} else {
			retry = busyInterval
			if result.more {
				delay = min(delay, job.moreDelay)
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func runMaintenanceJobOnce(
	ctx context.Context,
	recorder *metrics.JobRecorder,
	job maintenanceJob,
) (result maintenanceResult) {
	started := time.Now()
	ctx, event := logent.MaintenanceJob(ctx, job.name, job.interval)
	defer event.Done(ctx)
	defer func() {
		if recovered := recover(); recovered != nil {
			result = maintenanceResult{err: fmt.Errorf("maintenance job panicked: %v", recovered)}
			logpkg.Attach(ctx, logpkg.Fields{"error.stack": string(debug.Stack())})
		}
		logent.MaintenanceJobResult(ctx, result.worked, result.more, result.err)
		recorder.RecordRun(job.name, jobRunResult(ctx, result.err), time.Since(started))
	}()
	return job.run(ctx)
}

func jobRunResult(ctx context.Context, err error) metrics.JobResult {
	switch {
	case err != nil:
		return metrics.JobResultError
	case ctx.Err() != nil:
		return metrics.JobResultCanceled
	default:
		return metrics.JobResultSuccess
	}
}

func jitteredMaintenanceDelay(interval time.Duration) time.Duration {
	spread := interval / 10
	if spread <= 0 {
		return interval
	}
	return interval - spread + time.Duration(rand.Int64N(int64(2*spread)+1))
}

type maintenanceOutcome struct {
	interrupted bool
	err         error
}

func completedMaintenanceOutcome(ctx context.Context, err error) maintenanceOutcome {
	outcome := maintenanceOutcome{
		interrupted: errors.Is(ctx.Err(), context.Canceled),
		err:         err,
	}
	if outcome.interrupted && errutil.OnlyMatches(err, context.Canceled) {
		outcome.err = nil
	}
	return outcome
}
