package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/dbsafe"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type LaunchAgentInput struct {
	ProjectID     uuid.UUID
	ProfileID     uuid.UUID
	AgentConfigID uuid.UUID
	LaunchedBy    identitystore.PrincipalRecord
	Name          *string
	Message       string
	// MessageActor attributes the initial Message input. When nil, the actor
	// is derived from LaunchedBy, which must then be a user or org API key
	// principal.
	MessageActor            *ActorParams
	IdempotencyKey          string
	ArchiveAfterIdleMinutes *int
	DerivedConfig           *CreateAgentConfigInput
	DerivedBaseConfigID     uuid.UUID
	Subagent                *SubagentLaunch
	InitialInput            *LaunchInitialInput
	Subscriptions           []integrationstore.IntegrationSubscriptionAttachment
	Budgets                 []identitystore.BudgetAttachment
	CronTriggered           bool
	// TraceParent is the W3C traceparent of the launching request. The turn the
	// initial input opens joins that trace.
	TraceParent                string
	AssistantDefinitionVersion int32
	admission                  *launchAdmission
	spawnSourceToolCallID      uuid.UUID
}

type LaunchAgentResult struct {
	Agent               AgentRecord
	AgentConfig         AgentConfigRecord
	ConfigChange        AgentConfigChangeRecord
	MCPServers          []agentconfig.RuntimeMCPServer
	MCPConnections      []MCPConnectionRecord
	MachineBindings     []AgentMachineBindingRecord
	ProvisionMachineIDs []uuid.UUID
	AgentInput          AgentInputRecord
	InputContentBlocks  json.RawMessage
	IntegrationTarget   integrationstore.IntegrationTargetRecord
	Artifacts           []artifactstore.ArtifactRecord
	Created             bool
}

func (s *Store) LaunchAgent(
	ctx context.Context,
	input LaunchAgentInput,
) (LaunchAgentResult, error) {
	input, err := validateLaunchAgentInput(input)
	if err != nil {
		return LaunchAgentResult{}, err
	}
	result, err := agentexecution.Retry(ctx,
		"launch_agent",
		func(ctx context.Context) (LaunchAgentResult, error) {
			return s.launchAgentOnce(ctx, input)
		})
	if errors.Is(err, storeutil.ErrRetryTransaction) {
		return LaunchAgentResult{}, fmt.Errorf("agent profile changed during launch; retry: %w", storeerr.ErrConflict)
	}
	return result, err
}

func validateLaunchAgentInput(input LaunchAgentInput) (LaunchAgentInput, error) {
	if input.ProjectID == uuid.Nil || input.LaunchedBy.ID == uuid.Nil {
		return LaunchAgentInput{}, errors.New("project and launching principal are required")
	}
	if input.AgentConfigID != uuid.Nil && input.DerivedConfig != nil {
		return LaunchAgentInput{}, errors.New("only one of agent config or derived config may be given")
	}
	if input.AgentConfigID == uuid.Nil && input.DerivedConfig == nil && input.ProfileID == uuid.Nil {
		return LaunchAgentInput{}, errors.New("an agent profile, agent config, or derived config is required")
	}
	if len(input.Subscriptions) > integrationstore.MaxIntegrationSubscriptionsPerLaunch {
		return LaunchAgentInput{}, storeerr.InvalidRequest(errors.New("at most 100 launch subscriptions are allowed"))
	}
	if input.InitialInput != nil && (input.Message != "" || input.MessageActor != nil) {
		return LaunchAgentInput{}, storeerr.InvalidRequest(
			errors.New("initial_input is mutually exclusive with message and message_actor"),
		)
	}
	if input.Name != nil {
		name, err := resourcename.CanonicalizeAllowEmpty("agent name", *input.Name)
		if err != nil {
			return LaunchAgentInput{}, storeerr.InvalidRequest(err)
		}
		input.Name = &name
	}
	return input, nil
}

func (s *Store) LaunchAgentInUnit(
	ctx context.Context, unit *agentexecution.Unit, input LaunchAgentInput,
) (LaunchAgentResult, error) {
	input, err := validateLaunchAgentInput(input)
	if err != nil {
		return LaunchAgentResult{}, err
	}
	return s.launchAgentTx(ctx, unit, dbsqlc.New(unit.DB()), input)
}

func (s *Store) launchAgentOnce(
	ctx context.Context,
	input LaunchAgentInput,
) (LaunchAgentResult, error) {
	unit, err := s.cell.Begin(ctx)
	if err != nil {
		return LaunchAgentResult{}, err
	}
	defer func() { _ = unit.Rollback(ctx) }()
	tx := unit.DB()

	result, err := s.launchAgentTx(ctx, unit, dbsqlc.New(tx), input)
	if err != nil {
		return LaunchAgentResult{}, err
	}
	scope := "launch agent"
	if !result.Created {
		scope = "idempotent launch agent"
	}
	if err := unit.Commit(ctx, scope); err != nil {
		return LaunchAgentResult{}, err
	}
	return result, nil
}

func (s *Store) launchAgentTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	input LaunchAgentInput,
) (LaunchAgentResult, error) {
	tx := unit.DB()
	project, err := loadProjectTx(ctx, qtx, input.ProjectID)
	if err != nil {
		return LaunchAgentResult{}, err
	}
	if err := lifecyclelock.EnterActiveProject(ctx, tx, project.OrgID, input.ProjectID); err != nil {
		return LaunchAgentResult{}, err
	}
	if result, found, err := launchReplayMaybeTx(ctx, qtx, input); err != nil || found {
		return result, err
	}
	initial, initialBlocks, err := prepareLaunchInitialInput(input)
	if err != nil {
		return launchReplayAfterFailureTx(ctx, qtx, input, err)
	}
	var originIntegrations []uuid.UUID
	if initial != nil && initial.Origin != nil {
		originIntegrations = append(originIntegrations, initial.Origin.IntegrationID)
	}
	for _, subscription := range input.Subscriptions {
		originIntegrations = append(originIntegrations, subscription.IntegrationID)
	}
	profileConfigID, err := launchProfileConfigIDTx(ctx, qtx, input)
	if err != nil {
		return launchReplayAfterFailureTx(ctx, qtx, input, err)
	}
	lockInput := input
	if profileConfigID != uuid.Nil {
		lockInput.AgentConfigID = profileConfigID
	}
	resources, err := launchIntegrationIDsTx(ctx, qtx, lockInput)
	if err != nil {
		return launchReplayAfterFailureTx(ctx, qtx, input, err)
	}
	// Lock order: project -> all integrations -> receipt -> conversation -> launch key ->
	// profile -> machine sources/model -> agent. Inbox admission must already hold
	// every integration gate used by this nested launch to avoid re-entering an earlier class.
	if err := integrationstore.LockIntegrationsTx(
		ctx,
		tx,
		input.ProjectID,
		resources,
		originIntegrations...); err != nil {
		return launchReplayAfterFailureTx(ctx, qtx, input, err)
	}
	var origins []AgentInputOrigin
	if initial != nil && initial.Origin != nil {
		origins = append(origins, *initial.Origin)
	}
	subscriptions := make([]integrationstore.RegisterIntegrationSubscriptionInput, 0, len(input.Subscriptions))
	for _, attachment := range input.Subscriptions {
		prepared, err := integrationstore.PrepareIntegrationSubscriptionTx(ctx, tx, input.ProjectID, attachment)
		if err != nil {
			return launchReplayAfterFailureTx(ctx, qtx, input, err)
		}
		subscriptions = append(subscriptions, prepared)
		origins = append(origins, AgentInputOrigin{IntegrationID: prepared.IntegrationID, Address: prepared.Address})
	}
	if err := lockIntegrationConversationsTx(ctx, tx, input.ProjectID, origins...); err != nil {
		return launchReplayAfterFailureTx(ctx, qtx, input, err)
	}
	if input.IdempotencyKey != "" {
		if err := qtx.LockAgentLaunchIdempotencyKey(ctx, dbsqlc.LockAgentLaunchIdempotencyKeyParams{
			ProjectID:      input.ProjectID,
			IdempotencyKey: input.IdempotencyKey,
		}); err != nil {
			return LaunchAgentResult{}, fmt.Errorf("lock agent launch idempotency key: %w", err)
		}
	}

	if result, found, err := launchReplayMaybeTx(ctx, qtx, input); err != nil || found {
		return result, err
	}
	if err := dbsafe.Text(input.Message); err != nil {
		return LaunchAgentResult{}, storeerr.InvalidRequest(fmt.Errorf("message %w", err))
	}
	var profile *AgentProfileRecord
	if input.ProfileID != uuid.Nil {
		record, err := lockAgentProfileForLaunchTx(ctx, qtx, input.ProjectID, input.ProfileID)
		if err != nil {
			return LaunchAgentResult{}, err
		}
		profile = &record
	}
	if input.Subagent != nil {
		if err := lockSubagentParentSourcesTx(ctx, tx, *input.Subagent); err != nil {
			return LaunchAgentResult{}, err
		}
	}
	agentName := launchAgentName(input.Name, profile)
	configID := input.AgentConfigID
	if input.DerivedBaseConfigID != uuid.Nil {
		if err := requireProfileConfigTx(ctx, qtx, input.ProjectID, profile, input.DerivedBaseConfigID); err != nil {
			return LaunchAgentResult{}, err
		}
	}
	switch {
	case input.DerivedConfig != nil:
		derived := *input.DerivedConfig
		derived.OrgID = project.OrgID
		derived.ProjectID = input.ProjectID
		created, err := insertAgentConfigTx(ctx, qtx, derived, unit.TrackCreation)
		if err != nil {
			return LaunchAgentResult{}, err
		}
		configID = created.ID
	case configID == uuid.Nil && profile != nil:
		if profile.CurrentConfigID != profileConfigID {
			return LaunchAgentResult{}, fmt.Errorf(
				"agent profile %q changed its config during launch; retry: %w", profile.Name, storeutil.ErrRetryTransaction,
			)
		}
		configID = profile.CurrentConfigID
	}
	config, contract, err := launchConfigTx(ctx, qtx, input.ProjectID, configID)
	if err != nil {
		return LaunchAgentResult{}, err
	}
	if input.DerivedBaseConfigID != uuid.Nil {
		err = validateSavedAgentConfigContractTx(ctx, qtx, config)
	} else {
		err = lockAgentConfigForUseTx(ctx, qtx, config)
	}
	if err != nil {
		return LaunchAgentResult{}, err
	}
	if input.CronTriggered || (input.admission != nil && input.admission.Scheduled) {
		if err := requireCronTriggerWorkAllowedTx(ctx, qtx, dbsqlc.CronTriggerManagedWorkDeniedParams{
			ProjectID: input.ProjectID, AgentConfigID: &config.ID,
		}); err != nil {
			return LaunchAgentResult{}, err
		}
	}
	machineSources, err := decodeLaunchMachineSources(contract)
	if err != nil {
		return LaunchAgentResult{}, err
	}
	insertInput := insertAgentInput{
		ProjectID:               input.ProjectID,
		AgentProfileID:          input.ProfileID,
		Name:                    agentName,
		CurrentConfigID:         config.ID,
		IdempotencyKey:          input.IdempotencyKey,
		ArchiveAfterIdleMinutes: input.ArchiveAfterIdleMinutes,

		AssistantDefinitionVersion: input.AssistantDefinitionVersion,
	}
	if input.admission != nil {
		insertInput.ID = input.admission.AgentID
	}
	var subagentPlan agentexecution.MutationPlan
	if input.Subagent != nil {
		subagentPlan, err = unit.PlanSubagentLaunch(ctx, input.ProjectID, input.Subagent.ParentAgentID)
		if err != nil {
			return LaunchAgentResult{}, err
		}
	}
	var sharedBindings []dbsqlc.ListParentMachineBindingsForSharingRow
	if input.Subagent != nil {
		machineSources = nil
		sharedBindings, err = lockParentMachineBindingsForSharingTx(
			ctx, tx, qtx, project.OrgID, input.ProjectID, input.Subagent.ParentAgentID,
		)
		if err != nil {
			return LaunchAgentResult{}, err
		}
		if err := admitSubagentLaunchTx(ctx, unit, qtx, subagentPlan, input.ProjectID, *input.Subagent); err != nil {
			return LaunchAgentResult{}, err
		}
		insertInput.ParentAgentID = input.Subagent.ParentAgentID
		insertInput.SubagentKey = input.Subagent.Key
	}
	if err := s.resolveLaunchMachineSourcesTx(ctx, tx, qtx, project.OrgID, input.ProjectID, machineSources); err != nil {
		return LaunchAgentResult{}, err
	}
	agent, err := insertAdmittedAgentTx(ctx, unit, insertInput)
	if err != nil {
		return LaunchAgentResult{}, err
	}
	result := LaunchAgentResult{
		Agent:       agent,
		AgentConfig: config,
		MCPServers:  contract.MCPServers,
		Created:     true,
	}
	for _, source := range machineSources {
		if source.PoolGrantForLaunch.ID == uuid.Nil {
			continue
		}
		if err := ensurePoolCapacityForConfigTx(
			ctx,
			qtx,
			project.OrgID,
			input.ProjectID,
			source.PoolGrantForLaunch,
			source.Provisioning,
			source.Contract.InitialNumMachines,
		); err != nil {
			return LaunchAgentResult{}, err
		}
	}
	configChange, err := activateNewAgentConfigTx(ctx, unit, qtx, ActivateAgentConfigInput{
		ProjectID:      input.ProjectID,
		AgentID:        agent.ID,
		AgentConfigID:  config.ID,
		ActorType:      input.LaunchedBy.Type,
		ActorID:        input.LaunchedBy.ID,
		Reason:         "launch",
		IdempotencyKey: "launch:" + agent.ID.String(),
	})
	if err != nil {
		return LaunchAgentResult{}, err
	}
	result.Agent = agent
	result.ConfigChange = configChange
	for i := range subscriptions {
		subscriptions[i].AgentID = agent.ID
	}
	if _, err := integrationstore.RegisterIntegrationSubscriptionsTx(ctx, tx, subscriptions); err != nil {
		return LaunchAgentResult{}, err
	}
	if err := identitystore.CreateBudgetsTx(ctx, tx, identitystore.CreateBudgetInput{
		OrgID: project.OrgID, ProjectID: &input.ProjectID, AgentID: &agent.ID,
	}, input.Budgets); err != nil {
		return LaunchAgentResult{}, err
	}

	result.MCPConnections, err = createAgentMCPConnectionsTx(
		ctx,
		qtx,
		input.ProjectID,
		agent.ID,
		contract.MCPServers,
	)
	if err != nil {
		return LaunchAgentResult{}, err
	}

	bindingRequests, err := expandLaunchMachineBindingRequests(machineSources)
	if err != nil {
		return LaunchAgentResult{}, err
	}
	result.MachineBindings = make([]AgentMachineBindingRecord, 0, len(bindingRequests))
	for _, bindingRequest := range bindingRequests {
		source := bindingRequest.Source
		switch {
		case source.GrantID != uuid.Nil:
			envOverlay, secretEnvOverlay, err := MachineEnvironmentOverlayToColumns(
				source.BindingConfig.EnvironmentOverlay,
			)
			if err != nil {
				return LaunchAgentResult{}, fmt.Errorf("prepare machine source environment: %w", err)
			}
			binding, err := insertAgentMachineBindingTx(ctx, qtx, insertAgentMachineBindingInput{
				ProjectID:             input.ProjectID,
				AgentID:               agent.ID,
				ProjectMachineGrantID: source.GrantID,
				BindingKind:           MachineBindingKindExplicit,
				Description:           source.Contract.Description,
				Cwd:                   source.BindingConfig.Cwd,
				EnvOverlay:            envOverlay,
				SecretEnvOverlay:      secretEnvOverlay,
				Metadata:              json.RawMessage(`{}`),
			})
			if err != nil {
				return LaunchAgentResult{}, err
			}
			result.MachineBindings = append(result.MachineBindings, binding)
		case source.PoolGrantForLaunch.ID != uuid.Nil:
			binding, err := allocateNewPoolMachineForAgentTx(
				ctx,
				unit,
				qtx,
				project.OrgID,
				input.ProjectID,
				agent.ID,
				bindingRequest,
			)
			if err != nil {
				return LaunchAgentResult{}, err
			}
			result.MachineBindings = append(result.MachineBindings, binding)
			result.ProvisionMachineIDs = append(result.ProvisionMachineIDs, binding.MachineID)
		}
	}
	if input.Subagent != nil {
		shared, err := shareParentMachineBindingsTx(ctx, qtx, input.ProjectID, agent.ID, sharedBindings)
		if err != nil {
			return LaunchAgentResult{}, err
		}
		result.MachineBindings = append(result.MachineBindings, shared...)
	}
	if initial != nil {
		if err := s.insertLaunchInitialContentInputTx(
			ctx,
			unit,
			agent,
			input,
			*initial,
			initialBlocks,
			input.admission,
			&result,
		); err != nil {
			return LaunchAgentResult{}, err
		}
	}
	return result, nil
}

// This path cannot resume admission: integration/conversation gates would invert the
// lock order after acquiring the launch key to await a concurrent commit.
func launchReplayAfterFailureTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input LaunchAgentInput,
	launchErr error,
) (LaunchAgentResult, error) {
	if input.IdempotencyKey == "" {
		return LaunchAgentResult{}, launchErr
	}
	if err := qtx.LockAgentLaunchIdempotencyKey(ctx, dbsqlc.LockAgentLaunchIdempotencyKeyParams{
		ProjectID: input.ProjectID, IdempotencyKey: input.IdempotencyKey,
	}); err != nil {
		return LaunchAgentResult{}, errors.Join(launchErr, fmt.Errorf("lock failed launch for replay: %w", err))
	}
	if result, found, err := launchReplayMaybeTx(ctx, qtx, input); err != nil || found {
		return result, err
	}
	return LaunchAgentResult{}, launchErr
}

func (s *Store) GetAgentLaunchReplay(
	ctx context.Context,
	projectID uuid.UUID,
	idempotencyKey string,
) (AgentRecord, bool, error) {
	result, found, err := launchReplayMaybeTx(ctx, s.q, LaunchAgentInput{
		ProjectID: projectID, IdempotencyKey: idempotencyKey,
	})
	return result.Agent, found, err
}

func launchReplayMaybeTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input LaunchAgentInput,
) (LaunchAgentResult, bool, error) {
	if input.IdempotencyKey == "" {
		return LaunchAgentResult{}, false, nil
	}
	row, err := qtx.GetAgentByIdempotencyKey(
		ctx,
		dbsqlc.GetAgentByIdempotencyKeyParams{
			ProjectID:      input.ProjectID,
			IdempotencyKey: input.IdempotencyKey,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return LaunchAgentResult{}, false, nil
	}
	if err != nil {
		return LaunchAgentResult{}, false, fmt.Errorf("load idempotent launch agent: %w", err)
	}
	agent := agentRecordFromIdempotencySQLC(row)
	if input.admission != nil && agent.ID != input.admission.AgentID {
		return LaunchAgentResult{}, false, storeerr.ErrIdempotencyConflict
	}
	return LaunchAgentResult{Agent: agent}, true, nil
}

func launchProfileConfigIDTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	input LaunchAgentInput,
) (uuid.UUID, error) {
	if input.ProfileID == uuid.Nil || input.AgentConfigID != uuid.Nil || input.DerivedConfig != nil {
		return uuid.Nil, nil
	}
	profile, err := loadAgentProfileTx(ctx, qtx, input.ProjectID, input.ProfileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, storeerr.ErrNotFound
	}
	if err != nil {
		return uuid.Nil, err
	}
	return profile.CurrentConfigID, nil
}

func requireProfileConfigTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID uuid.UUID,
	profile *AgentProfileRecord,
	configID uuid.UUID,
) error {
	if profile == nil {
		_, err := loadAgentConfigTx(ctx, qtx, projectID, configID)
		return err
	}
	if configID == profile.CurrentConfigID {
		return nil
	}
	matched, err := qtx.AgentProfileVersionExistsForConfig(
		ctx,
		dbsqlc.AgentProfileVersionExistsForConfigParams{
			ProjectID:     projectID,
			ProfileID:     profile.ID,
			AgentConfigID: configID,
		},
	)
	if err != nil {
		return fmt.Errorf("check agent config belongs to agent profile: %w", err)
	}
	if !matched {
		return fmt.Errorf("agent config does not belong to agent profile %q: %w", profile.Name, storeerr.ErrNotFound)
	}
	return nil
}

func launchConfigTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID uuid.UUID,
	configID uuid.UUID,
) (AgentConfigRecord, agentconfig.RuntimeContract, error) {
	if configID == uuid.Nil {
		return AgentConfigRecord{}, agentconfig.RuntimeContract{}, errors.New(
			"agent config is required",
		)
	}
	config, err := loadAgentConfigTx(ctx, qtx, projectID, configID)
	if err != nil {
		return AgentConfigRecord{}, agentconfig.RuntimeContract{}, err
	}
	contract, err := launchableRuntimeContract(config)
	if err != nil {
		return AgentConfigRecord{}, agentconfig.RuntimeContract{}, err
	}
	return config, contract, nil
}

func launchAgentName(name *string, profile *AgentProfileRecord) string {
	if name != nil {
		return *name
	}
	if profile != nil {
		return profile.Name
	}
	return ""
}

func createAgentMCPConnectionsTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
	servers []agentconfig.RuntimeMCPServer,
) ([]MCPConnectionRecord, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	out := make([]MCPConnectionRecord, 0, len(servers))
	for _, server := range servers {
		configHash, err := MCPServerConfigHash(server)
		if err != nil {
			return nil, fmt.Errorf("hash mcp server %q config: %w", server.ServerKey, err)
		}
		row, err := qtx.GetOrCreateMCPConnection(ctx, dbsqlc.GetOrCreateMCPConnectionParams{
			ProjectID:   projectID,
			AgentID:     agentID,
			ServerKey:   server.ServerKey,
			EndpointUrl: server.URL,
			ConfigHash:  configHash,
		})
		if err != nil {
			return nil, fmt.Errorf("create agent mcp connection %q: %w", server.ServerKey, err)
		}
		out = append(out, mcpConnectionRecordFromSQLC(row))
	}
	return out, nil
}

func launchableRuntimeContract(config AgentConfigRecord) (agentconfig.RuntimeContract, error) {
	contract, err := agentconfig.RuntimeContractFromCompiled(
		config.CompiledDefinition,
		config.EffectiveDefinitionHash,
	)
	if err != nil {
		return agentconfig.RuntimeContract{}, fmt.Errorf(
			"agent config runtime contract is not launchable: %w",
			errors.Join(storeerr.ErrStateTransitionConflict, err),
		)
	}
	return contract, nil
}
