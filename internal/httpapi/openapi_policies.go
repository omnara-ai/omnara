package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"sort"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
)

type operationScopeKind int

const (
	scopeKindNone operationScopeKind = iota
	scopeKindOrg
	scopeKindProject
	scopeKindAgent
	scopeKindMachine
	scopeKindCustom
)

type operationPrincipalKind int

const (
	principalKindUser operationPrincipalKind = iota
	principalKindAccount
	principalKindBrowserSession
	principalKindMachineDaemon
	principalKindPublic
)

type operationScope struct {
	kind   operationScopeKind
	action string
	note   string
}

func noScope() operationScope { return operationScope{kind: scopeKindNone} }
func orgScope(action string) operationScope {
	return operationScope{kind: scopeKindOrg, action: action}
}
func projectScope(action string) operationScope {
	return operationScope{kind: scopeKindProject, action: action}
}
func agentScope(action string) operationScope {
	return operationScope{kind: scopeKindAgent, action: action}
}
func machineScope(action string) operationScope {
	return operationScope{kind: scopeKindMachine, action: action}
}
func customScope(note string) operationScope {
	return operationScope{kind: scopeKindCustom, note: note}
}

type operationID string

const (
	operationCreateIntegrationOAuthSetup           operationID = "CreateIntegrationOAuthSetup"
	operationCreateIntegrationSlackSetup           operationID = "CreateIntegrationSlackSetup"
	operationCreateIntegrationGitHubSetup          operationID = "CreateIntegrationGitHubSetup"
	operationInspectIntegrationGitHubInstallations operationID = "InspectIntegrationGitHubInstallations"
	operationListIntegrationGitHubRepositories     operationID = "ListIntegrationGitHubRepositories"
)

const (
	operationAcceptInvitation              operationID = "AcceptInvitation"
	operationBootstrapDaemon               operationID = "BootstrapDaemon"
	operationCancelAgent                   operationID = "CancelAgent"
	operationCancelQueuedBacklogInput      operationID = "CancelQueuedBacklogInput"
	operationConnectBYOMachine             operationID = "ConnectBYOMachine"
	operationCreateAgent                   operationID = "CreateAgent"
	operationCreateAgentConfig             operationID = "CreateAgentConfig"
	operationResolveAgentConfigTools       operationID = "ResolveAgentConfigTools"
	operationEditAgentConfigs              operationID = "EditAgentConfigs"
	operationCreateAgentInput              operationID = "CreateAgentInput"
	operationCreateAgentProfile            operationID = "CreateAgentProfile"
	operationCreateBYOMachineDaemonToken   operationID = "CreateBYOMachineDaemonToken"
	operationCreateConfiguredModel         operationID = "CreateConfiguredModel"
	operationListToolCalls                 operationID = "ListToolCalls"
	operationGetToolCall                   operationID = "GetToolCall"
	operationListProjectToolCalls          operationID = "ListProjectToolCalls"
	operationSubmitToolCallResult          operationID = "SubmitToolCallResult"
	operationCreateMachine                 operationID = "CreateMachine"
	operationCreateMachinePool             operationID = "CreateMachinePool"
	operationCheckMachinePoolConnection    operationID = "CheckMachinePoolConnection"
	operationCreateModelProviderConfig     operationID = "CreateModelProviderConfig"
	operationCreateOrgAPIKey               operationID = "CreateOrgAPIKey"
	operationCreateOrgInvitation           operationID = "CreateOrgInvitation"
	operationCreateSecret                  operationID = "CreateSecret"
	operationCreateSecretGrant             operationID = "CreateSecretGrant"
	operationCreateSecretVersion           operationID = "CreateSecretVersion"
	operationDeleteSecret                  operationID = "DeleteSecret"
	operationDeleteSecretGrant             operationID = "DeleteSecretGrant"
	operationGetSecret                     operationID = "GetSecret"
	operationGetProjectAvailableSecret     operationID = "GetProjectAvailableSecret"
	operationListSecrets                   operationID = "ListSecrets"
	operationListSecretGrants              operationID = "ListSecretGrants"
	operationListProjectAvailableSecrets   operationID = "ListProjectAvailableSecrets"
	operationStartSecretMCPOAuth           operationID = "StartSecretMCPOAuth"
	operationUpdateSecret                  operationID = "UpdateSecret"
	operationCreateSkill                   operationID = "CreateSkill"
	operationCreateSkillGrant              operationID = "CreateSkillGrant"
	operationCreateOrganization            operationID = "CreateOrganization"
	operationListOrganizations             operationID = "ListOrganizations"
	operationGetCurrentOrgMembership       operationID = "GetCurrentOrgMembership"
	operationUpdateCurrentOrgMembership    operationID = "UpdateCurrentOrgMembership"
	operationCreateAssistantAgent          operationID = "CreateAssistantAgent"
	operationCreatePersonalAccessToken     operationID = "CreatePersonalAccessToken"
	operationCreateProject                 operationID = "CreateProject"
	operationCreateProjectMachineGrant     operationID = "CreateProjectMachineGrant"
	operationCreateProjectMachinePoolGrant operationID = "CreateProjectMachinePoolGrant"
	operationCreateProjectModelGrant       operationID = "CreateProjectModelGrant"
	operationCreateCronTrigger             operationID = "CreateCronTrigger"
	operationCreateEventWebhook            operationID = "CreateEventWebhook"
	operationConfigureIntegration          operationID = "ConfigureIntegration"
	operationDisconnectIntegration         operationID = "DisconnectIntegration"
	operationListIntegrationDefinitions    operationID = "ListIntegrationDefinitions"

	operationCreateIntegration             operationID = "CreateIntegration"
	operationUpdateIntegration             operationID = "UpdateIntegration"
	operationDeleteIntegration             operationID = "DeleteIntegration"
	operationGetIntegration                operationID = "GetIntegration"
	operationListIntegrations              operationID = "ListIntegrations"
	operationListIntegrationSubscriptions  operationID = "ListIntegrationSubscriptions"
	operationCreateIntegrationSubscription operationID = "CreateIntegrationSubscription"
	operationDeleteIntegrationSubscription operationID = "DeleteIntegrationSubscription"
	operationListCronTriggers              operationID = "ListCronTriggers"
	operationListEventWebhooks             operationID = "ListEventWebhooks"
	operationGetCronTrigger                operationID = "GetCronTrigger"
	operationUpdateCronTrigger             operationID = "UpdateCronTrigger"
	operationUpdateEventWebhook            operationID = "UpdateEventWebhook"
	operationDeleteCronTrigger             operationID = "DeleteCronTrigger"
	operationRunCronTrigger                operationID = "RunCronTrigger"
	operationDeleteEventWebhook            operationID = "DeleteEventWebhook"
	operationCreateOtelExporter            operationID = "CreateOtelExporter"
	operationListOtelExporters             operationID = "ListOtelExporters"
	operationListOrgOtelExporters          operationID = "ListOrgOtelExporters"
	operationGetOtelExporter               operationID = "GetOtelExporter"
	operationUpdateOtelExporter            operationID = "UpdateOtelExporter"
	operationDeleteOtelExporter            operationID = "DeleteOtelExporter"
	operationGetTurnTrace                  operationID = "GetTurnTrace"
	operationDeclineInvitation             operationID = "DeclineInvitation"
	operationArchiveAgent                  operationID = "ArchiveAgent"
	operationDeleteAgentProfile            operationID = "DeleteAgentProfile"
	operationDeleteCurrentUser             operationID = "DeleteCurrentUser"
	operationDeleteOrganization            operationID = "DeleteOrganization"
	operationDeleteProject                 operationID = "DeleteProject"
	operationGetProject                    operationID = "GetProject"
	operationUpdateProject                 operationID = "UpdateProject"
	operationGetEventWebhook               operationID = "GetEventWebhook"
	operationGetConfiguredModel            operationID = "GetConfiguredModel"
	operationGetProjectModelGrant          operationID = "GetProjectModelGrant"
	operationGetProjectMachineGrant        operationID = "GetProjectMachineGrant"
	operationGetSkillGrant                 operationID = "GetSkillGrant"
	operationGetSecretGrant                operationID = "GetSecretGrant"
	operationGetIntegrationSubscription    operationID = "GetIntegrationSubscription"
	operationDeleteConfiguredModel         operationID = "DeleteConfiguredModel"
	operationDeleteMachine                 operationID = "DeleteMachine"
	operationDeleteMachinePool             operationID = "DeleteMachinePool"
	operationDeleteModelProviderConfig     operationID = "DeleteModelProviderConfig"
	operationDeleteSkill                   operationID = "DeleteSkill"
	operationDeleteSkillGrant              operationID = "DeleteSkillGrant"
	operationDemoteSteeringInputToQueued   operationID = "DemoteSteeringInputToQueued"
	operationEndMachineDaemonRuntime       operationID = "EndMachineDaemonRuntime"
	operationGetAgent                      operationID = "GetAgent"
	operationListAgentSubagents            operationID = "ListAgentSubagents"
	operationGetAgentConfig                operationID = "GetAgentConfig"
	operationGetAgentConfigGeneratedSource operationID = "GetAgentConfigGeneratedSource"
	operationGetAgentProfile               operationID = "GetAgentProfile"
	operationGetArtifact                   operationID = "GetArtifact"
	operationGetArtifactContent            operationID = "GetArtifactContent"
	operationGetCurrentUser                operationID = "GetCurrentUser"
	operationGetDaemonGitCredentials       operationID = "GetDaemonGitCredentials"
	operationGetDaemonSkillArchive         operationID = "GetDaemonSkillArchive"
	operationGetMachine                    operationID = "GetMachine"
	operationGetOrgAPIKey                  operationID = "GetOrgAPIKey"
	operationGetOrgOverview                operationID = "GetOrgOverview"
	operationGetOrgUsage                   operationID = "GetOrgUsage"
	operationGetOrgMachineUsage            operationID = "GetOrgMachineUsage"
	operationListBudgets                   operationID = "ListBudgets"
	operationCreateBudget                  operationID = "CreateBudget"
	operationGetBudget                     operationID = "GetBudget"
	operationUpdateBudget                  operationID = "UpdateBudget"
	operationDeleteBudget                  operationID = "DeleteBudget"
	operationGetProjectUsage               operationID = "GetProjectUsage"
	operationGetProjectMachineUsage        operationID = "GetProjectMachineUsage"
	operationGetAgentProfileUsage          operationID = "GetAgentProfileUsage"
	operationGetAgentProfileMachineUsage   operationID = "GetAgentProfileMachineUsage"
	operationGetAgentUsage                 operationID = "GetAgentUsage"
	operationGetAgentMachineUsage          operationID = "GetAgentMachineUsage"
	operationGetOrgUsageTimeseries         operationID = "GetOrgUsageTimeseries"
	operationGetOrgMachineUsageTimeseries  operationID = "GetOrgMachineUsageTimeseries"
	operationGetMachinePool                operationID = "GetMachinePool"
	operationGetModelCatalog               operationID = "GetModelCatalog"
	operationGetModelProviderConfig        operationID = "GetModelProviderConfig"
	operationGetSkill                      operationID = "GetSkill"
	operationUpdateSkill                   operationID = "UpdateSkill"
	operationGetToolCatalog                operationID = "GetToolCatalog"
	operationListMCPServers                operationID = "ListMCPServers"
	operationListMCPServerTools            operationID = "ListMCPServerTools"
	operationGetProjectMachinePoolGrant    operationID = "GetProjectMachinePoolGrant"
	operationCreateMemoryStore             operationID = "CreateMemoryStore"
	operationListMemoryStores              operationID = "ListMemoryStores"
	operationListOrgMemoryStores           operationID = "ListOrgMemoryStores"
	operationGetMemoryStore                operationID = "GetMemoryStore"
	operationUpdateMemoryStore             operationID = "UpdateMemoryStore"
	operationDeleteMemoryStore             operationID = "DeleteMemoryStore"
	operationListMemoryFiles               operationID = "ListMemoryFiles"
	operationDownloadMemoryFile            operationID = "DownloadMemoryFile"
	operationWriteMemoryFile               operationID = "WriteMemoryFile"
	operationDeleteMemoryFile              operationID = "DeleteMemoryFile"
	operationUploadDaemonFile              operationID = "UploadDaemonFile"
	operationDownloadDaemonFile            operationID = "DownloadDaemonFile"
	operationListActors                    operationID = "ListActors"
	operationGetActor                      operationID = "GetActor"
	operationPutActor                      operationID = "PutActor"
	operationListAgentInteractions         operationID = "ListAgentInteractions"
	operationListProjectInteractions       operationID = "ListProjectInteractions"
	operationListAgentProfiles             operationID = "ListAgentProfiles"
	operationListAgents                    operationID = "ListAgents"
	operationListBYOMachineDaemonTokens    operationID = "ListBYOMachineDaemonTokens"
	operationListConfiguredModels          operationID = "ListConfiguredModels"
	operationListEvents                    operationID = "ListEvents"
	operationListMachinePools              operationID = "ListMachinePools"
	operationListModelProviderConfigs      operationID = "ListModelProviderConfigs"
	operationListMemberProjectAccess       operationID = "ListMemberProjectAccess"
	operationListOrgAPIKeys                operationID = "ListOrgAPIKeys"
	operationListOrgAgents                 operationID = "ListOrgAgents"
	operationListOrgIntegrations           operationID = "ListOrgIntegrations"
	operationListOrgAgentProfiles          operationID = "ListOrgAgentProfiles"
	operationListOrgInvitations            operationID = "ListOrgInvitations"
	operationListOrgMembers                operationID = "ListOrgMembers"
	operationListSkills                    operationID = "ListSkills"
	operationListSkillGrants               operationID = "ListSkillGrants"
	operationListProjectAvailableSkills    operationID = "ListProjectAvailableSkills"
	operationListPendingInvitations        operationID = "ListPendingInvitations"
	operationListPersonalAccessTokens      operationID = "ListPersonalAccessTokens"
	operationListProjectMachineGrants      operationID = "ListProjectMachineGrants"
	operationListProjectMachinePoolGrants  operationID = "ListProjectMachinePoolGrants"
	operationListProjectModelGrants        operationID = "ListProjectModelGrants"
	operationListQueuedBacklogInputs       operationID = "ListQueuedBacklogInputs"
	operationListTurnEvents                operationID = "ListTurnEvents"
	operationListTurns                     operationID = "ListTurns"
	operationListVisibleMachines           operationID = "ListVisibleMachines"
	operationListVisibleProjectMachines    operationID = "ListVisibleProjectMachines"
	operationListVisibleProjects           operationID = "ListVisibleProjects"
	operationMoveQueuedBacklogInput        operationID = "MoveQueuedBacklogInput"
	operationPromoteQueuedInputToSteering  operationID = "PromoteQueuedInputToSteering"
	operationRegisterMachineDaemonRuntime  operationID = "RegisterMachineDaemonRuntime"
	operationRecordMachineFailure          operationID = "RecordMachineFailure"
	operationRemoveMemberProjectAccess     operationID = "RemoveMemberProjectAccess"
	operationRenameAgentProfile            operationID = "RenameAgentProfile"
	operationRemoveOrgMember               operationID = "RemoveOrgMember"
	operationResolveAgentInteraction       operationID = "ResolveAgentInteraction"
	operationRevokeMachineDaemonToken      operationID = "RevokeMachineDaemonToken"
	operationDeleteOrgInvitation           operationID = "DeleteOrgInvitation"
	operationRevokeOrgAPIKey               operationID = "RevokeOrgAPIKey"
	operationRevokePersonalAccessToken     operationID = "RevokePersonalAccessToken"
	operationDeleteProjectMachineGrant     operationID = "DeleteProjectMachineGrant"
	operationDeleteProjectMachinePoolGrant operationID = "DeleteProjectMachinePoolGrant"
	operationDeleteProjectModelGrant       operationID = "DeleteProjectModelGrant"
	operationSetMemberProjectAccess        operationID = "SetMemberProjectAccess"
	operationSleepMachineDaemonRuntime     operationID = "SleepMachineDaemonRuntime"
	operationSocketMachineDaemonRuntime    operationID = "SocketMachineDaemonRuntime"
	operationStreamEvents                  operationID = "StreamEvents"
	operationUpdateAgentConfig             operationID = "UpdateAgentConfig"
	operationUpdateAgentProfile            operationID = "UpdateAgentProfile"
	operationUpdateConfiguredModel         operationID = "UpdateConfiguredModel"
	operationUpdateMachinePool             operationID = "UpdateMachinePool"
	operationUpdateMachine                 operationID = "UpdateMachine"
	operationUpdateModelProviderConfig     operationID = "UpdateModelProviderConfig"
	operationUpdateOrgAPIKey               operationID = "UpdateOrgAPIKey"
	operationListOrgAPIKeyProjectAccess    operationID = "ListOrgAPIKeyProjectAccess"
	operationSetOrgAPIKeyProjectRole       operationID = "SetOrgAPIKeyProjectRole"
	operationRemoveOrgAPIKeyProjectRole    operationID = "RemoveOrgAPIKeyProjectRole"
	operationUpdateOrgMember               operationID = "UpdateOrgMember"
	operationUpdateProjectMachinePoolGrant operationID = "UpdateProjectMachinePoolGrant"
	operationUpdateProjectModelGrant       operationID = "UpdateProjectModelGrant"
)

type operationPolicy struct {
	principal operationPrincipalKind
	scope     operationScope
}

func userPolicy(scope operationScope) operationPolicy {
	return operationPolicy{principal: principalKindUser, scope: scope}
}

func accountPolicy(scope operationScope) operationPolicy {
	return operationPolicy{principal: principalKindAccount, scope: scope}
}
func browserSessionPolicy(scope operationScope) operationPolicy {
	return operationPolicy{principal: principalKindBrowserSession, scope: scope}
}
func machineDaemonPolicy(scope operationScope) operationPolicy {
	return operationPolicy{principal: principalKindMachineDaemon, scope: scope}
}

type operationAuthorizer map[operationID]operationPolicy

func (a operationAuthorizer) policy(operation operationID) (operationPolicy, bool) {
	policy, ok := a[operation]
	return policy, ok
}

var openAPIOperationPolicies = map[operationID]operationPolicy{
	operationCreateIntegrationOAuthSetup:  userPolicy(projectScope(identitystore.ProjectActionManage)),
	operationCreateIntegrationSlackSetup:  userPolicy(projectScope(identitystore.ProjectActionManage)),
	operationCreateIntegrationGitHubSetup: browserSessionPolicy(projectScope(identitystore.ProjectActionManage)),
	operationInspectIntegrationGitHubInstallations: browserSessionPolicy(
		projectScope(identitystore.ProjectActionManage),
	),
	operationListIntegrationGitHubRepositories: accountPolicy(
		projectScope(identitystore.ProjectActionManage),
	),
	operationGetCurrentUser:    userPolicy(noScope()),
	operationDeleteCurrentUser: userPolicy(noScope()),
	operationGetDaemonGitCredentials: machineDaemonPolicy(
		customScope("machine daemon token + active process with original and current Git credentials authority"),
	),
	operationGetDaemonSkillArchive: machineDaemonPolicy(
		customScope("machine daemon token + machine-bound download capability"),
	),
	operationGetCurrentOrgMembership:    browserSessionPolicy(orgScope(identitystore.OrgActionRead)),
	operationUpdateCurrentOrgMembership: browserSessionPolicy(orgScope(identitystore.OrgActionRead)),
	operationCreateAssistantAgent:       browserSessionPolicy(orgScope(identitystore.OrgActionRead)),
	operationCreatePersonalAccessToken:  browserSessionPolicy(noScope()),
	operationListPersonalAccessTokens:   userPolicy(noScope()),
	operationRevokePersonalAccessToken:  userPolicy(noScope()),
	operationCreateOrgAPIKey:            browserSessionPolicy(orgScope(identitystore.OrgActionManage)),
	operationListOrgAPIKeys:             accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationGetOrgAPIKey:               accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationUpdateOrgAPIKey:            browserSessionPolicy(orgScope(identitystore.OrgActionManage)),
	operationRevokeOrgAPIKey:            browserSessionPolicy(orgScope(identitystore.OrgActionManage)),
	operationListOrgAPIKeyProjectAccess: accountPolicy(
		orgScope(identitystore.OrgActionManage),
	),
	operationSetOrgAPIKeyProjectRole: browserSessionPolicy(
		projectScope(identitystore.ProjectActionAccessManage),
	),
	operationRemoveOrgAPIKeyProjectRole: browserSessionPolicy(
		projectScope(identitystore.ProjectActionAccessManage),
	),
	operationListPendingInvitations: userPolicy(noScope()),
	operationAcceptInvitation:       userPolicy(noScope()),
	operationDeclineInvitation:      userPolicy(noScope()),
	operationCreateOrganization:     userPolicy(noScope()),
	operationListOrganizations:      accountPolicy(noScope()),

	operationCreateProject:              accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationGetProject:                 accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationUpdateProject:              accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationDeleteProject:              accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationListBudgets:                accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationCreateBudget:               accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationGetBudget:                  accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationUpdateBudget:               accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationDeleteBudget:               accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationDeleteOrganization:         accountPolicy(orgScope(identitystore.OrgActionOwn)),
	operationListOrgInvitations:         accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationCreateOrgInvitation:        accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationDeleteOrgInvitation:        accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationUpdateOrgMember:            accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationRemoveOrgMember:            accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationListMemberProjectAccess:    accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationCreateMachine:              accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationConnectBYOMachine:          accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationListMachinePools:           accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationCreateMachinePool:          accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationCheckMachinePoolConnection: userPolicy(orgScope(identitystore.OrgActionManage)),
	operationGetMachinePool:             accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationUpdateMachinePool:          accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationDeleteMachinePool:          accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationCreateModelProviderConfig:  accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationListModelProviderConfigs:   accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetModelProviderConfig:     accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationGetModelCatalog:            accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationUpdateModelProviderConfig:  accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationDeleteModelProviderConfig:  accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationCreateConfiguredModel:      accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationListConfiguredModels:       accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationGetConfiguredModel:         accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationUpdateConfiguredModel:      accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationDeleteConfiguredModel:      accountPolicy(orgScope(identitystore.OrgActionManage)),
	operationListOrgMembers:             accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetOrgOverview:             accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListOrgAgents:              accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListOrgIntegrations:        accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListOrgAgentProfiles:       accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListOrgMemoryStores:        accountPolicy(orgScope(identitystore.OrgActionRead)),

	operationGetOrgUsage:                  accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetOrgMachineUsage:           accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetProjectUsage:              accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetProjectMachineUsage:       accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetAgentProfileUsage:         accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetAgentProfileMachineUsage:  accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetAgentUsage:                accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationGetAgentMachineUsage:         accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationGetOrgUsageTimeseries:        accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetOrgMachineUsageTimeseries: accountPolicy(orgScope(identitystore.OrgActionRead)),

	operationListVisibleProjects:        accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListVisibleMachines:        accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationCreateSecret:               accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationCreateSecretGrant:          accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationCreateSecretVersion:        accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationDeleteSecret:               accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationDeleteSecretGrant:          accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetSecret:                  accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListSecrets:                accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListSecretGrants:           accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetSecretGrant:             accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationStartSecretMCPOAuth:        userPolicy(orgScope(identitystore.OrgActionRead)),
	operationUpdateSecret:               accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationCreateSkill:                accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationCreateSkillGrant:           accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationDeleteSkill:                accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationDeleteSkillGrant:           accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetSkill:                   accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationUpdateSkill:                accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListSkills:                 accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListSkillGrants:            accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetSkillGrant:              accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationListProjectAvailableSkills: accountPolicy(projectScope(identitystore.ProjectActionRead)),

	operationCreateMemoryStore:  accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationListMemoryStores:   accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetMemoryStore:     accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationUpdateMemoryStore:  accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationDeleteMemoryStore:  accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationListMemoryFiles:    accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationDownloadMemoryFile: accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationWriteMemoryFile:    accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationDeleteMemoryFile:   accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationUploadDaemonFile: machineDaemonPolicy(
		customScope("machine daemon token and active file transfer process"),
	),
	operationDownloadDaemonFile: machineDaemonPolicy(
		customScope("machine daemon token and active file transfer process"),
	),

	operationCreateAgentConfig:             accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationResolveAgentConfigTools:       accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationEditAgentConfigs:              accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationCreateAgentProfile:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationUpdateAgentProfile:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationRenameAgentProfile:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationDeleteAgentProfile:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationCreateCronTrigger:             accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationCreateEventWebhook:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationUpdateEventWebhook:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationDeleteEventWebhook:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationListEventWebhooks:             accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetEventWebhook:               accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationConfigureIntegration:          userPolicy(projectScope(identitystore.ProjectActionManage)),
	operationDisconnectIntegration:         accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationListIntegrationDefinitions:    accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationCreateIntegration:             accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationUpdateIntegration:             accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationDeleteIntegration:             accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationGetIntegration:                accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationListIntegrations:              accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationListIntegrationSubscriptions:  accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetIntegrationSubscription:    accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationCreateIntegrationSubscription: accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationDeleteIntegrationSubscription: accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationUpdateCronTrigger:             accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationDeleteCronTrigger:             accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationRunCronTrigger:                accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationGetCronTrigger:                accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationListCronTriggers:              accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetAgentConfig:                accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetAgentConfigGeneratedSource: accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetToolCatalog:                accountPolicy(noScope()),
	operationListMCPServers:                accountPolicy(noScope()),
	operationListMCPServerTools:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationGetAgentProfile:               accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationListAgentProfiles:             accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationListVisibleProjectMachines:    accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationListAgents:                    accountPolicy(projectScope(identitystore.AgentActionRead)),
	operationListProjectInteractions:       accountPolicy(projectScope(identitystore.AgentActionRead)),
	operationListProjectToolCalls:          accountPolicy(projectScope(identitystore.AgentActionRead)),
	operationListActors:                    accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetActor:                      accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationPutActor:                      accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationCreateAgent:                   accountPolicy(projectScope(identitystore.AgentActionOperate)),
	operationCreateProjectModelGrant:       accountPolicy(projectScope(identitystore.ProjectActionAccessManage)),
	operationSetMemberProjectAccess:        accountPolicy(projectScope(identitystore.ProjectActionAccessManage)),
	operationRemoveMemberProjectAccess:     accountPolicy(projectScope(identitystore.ProjectActionAccessManage)),
	operationListProjectAvailableSecrets:   accountPolicy(projectScope(identitystore.ProjectActionSecretsList)),
	operationGetProjectAvailableSecret:     accountPolicy(projectScope(identitystore.ProjectActionSecretsList)),
	operationListProjectModelGrants:        accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetProjectModelGrant:          accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationUpdateProjectModelGrant:       accountPolicy(projectScope(identitystore.ProjectActionAccessManage)),
	operationDeleteProjectModelGrant:       accountPolicy(projectScope(identitystore.ProjectActionAccessManage)),
	operationListProjectMachineGrants:      accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetProjectMachineGrant:        accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationListProjectMachinePoolGrants:  accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationGetProjectMachinePoolGrant:    accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationUpdateProjectMachinePoolGrant: accountPolicy(projectScope(identitystore.ProjectActionAccessManage)),
	operationDeleteProjectMachinePoolGrant: accountPolicy(projectScope(identitystore.ProjectActionAccessManage)),
	operationCreateProjectMachinePoolGrant: accountPolicy(projectScope(identitystore.ProjectActionAccessManage)),
	operationGetAgent:                      accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationListAgentSubagents:            accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationListQueuedBacklogInputs:       accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationListEvents:                    accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationListTurns:                     accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationListTurnEvents:                accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationGetTurnTrace:                  accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationCreateOtelExporter:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationListOtelExporters:             accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationListOrgOtelExporters:          accountPolicy(orgScope(identitystore.OrgActionRead)),
	operationGetOtelExporter:               accountPolicy(projectScope(identitystore.ProjectActionRead)),
	operationUpdateOtelExporter:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationDeleteOtelExporter:            accountPolicy(projectScope(identitystore.ProjectActionManage)),
	operationStreamEvents:                  accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationListAgentInteractions:         accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationGetArtifact:                   accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationGetArtifactContent:            accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationCancelAgent:                   accountPolicy(agentScope(identitystore.AgentActionOperate)),
	operationArchiveAgent:                  accountPolicy(agentScope(identitystore.ProjectActionManage)),
	operationCancelQueuedBacklogInput:      accountPolicy(agentScope(identitystore.AgentActionOperate)),
	operationMoveQueuedBacklogInput:        accountPolicy(agentScope(identitystore.AgentActionOperate)),
	operationPromoteQueuedInputToSteering:  accountPolicy(agentScope(identitystore.AgentActionOperate)),
	operationDemoteSteeringInputToQueued:   accountPolicy(agentScope(identitystore.AgentActionOperate)),
	operationCreateAgentInput:              accountPolicy(agentScope(identitystore.AgentActionOperate)),
	operationListToolCalls:                 accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationGetToolCall:                   accountPolicy(agentScope(identitystore.AgentActionRead)),
	operationSubmitToolCallResult:          accountPolicy(agentScope(identitystore.AgentActionOperate)),
	operationResolveAgentInteraction:       accountPolicy(agentScope(identitystore.AgentActionOperate)),
	operationUpdateAgentConfig:             accountPolicy(agentScope(identitystore.ProjectActionManage)),
	operationGetMachine:                    accountPolicy(machineScope(executionstore.MachineActionRead)),
	operationUpdateMachine:                 accountPolicy(machineScope(executionstore.MachineActionManage)),
	operationDeleteMachine:                 accountPolicy(machineScope(executionstore.MachineActionManage)),
	operationListBYOMachineDaemonTokens:    accountPolicy(machineScope(executionstore.MachineActionManage)),
	operationCreateBYOMachineDaemonToken:   accountPolicy(machineScope(executionstore.MachineActionManage)),
	operationRevokeMachineDaemonToken:      accountPolicy(machineScope(executionstore.MachineActionManage)),
	operationCreateProjectMachineGrant:     accountPolicy(customScope("project access-manage + BYO machine manage")),
	operationDeleteProjectMachineGrant: accountPolicy(
		customScope("project access-manage + machine manage on the grant's machine"),
	),
	operationBootstrapDaemon: machineDaemonPolicy(customScope("machine daemon token (bootstrap derives binding)")),
	operationRecordMachineFailure: machineDaemonPolicy(
		customScope("machine daemon token (token-derived machine)"),
	),
	operationRegisterMachineDaemonRuntime: machineDaemonPolicy(
		customScope("machine daemon token (token-derived machine)"),
	),
	operationEndMachineDaemonRuntime: machineDaemonPolicy(
		customScope("machine daemon token + token-scoped runtime ownership"),
	),
	operationSleepMachineDaemonRuntime: machineDaemonPolicy(
		customScope("machine daemon token + token-scoped runtime ownership"),
	),
	operationSocketMachineDaemonRuntime: machineDaemonPolicy(customScope("daemon runtime websocket upgrade")),
}

func newOpenAPIAuthorizer() (operationAuthorizer, error) {
	return buildOpenAPIAuthorizer(generatedStrictOpenAPIOperations(), openAPIOperationPolicies)
}

func buildOpenAPIAuthorizer(
	operations []operationID,
	policies map[operationID]operationPolicy,
) (operationAuthorizer, error) {
	operationSet := make(map[operationID]struct{}, len(operations))
	var duplicates []string
	for _, operation := range operations {
		if _, ok := operationSet[operation]; ok {
			duplicates = append(duplicates, string(operation))
			continue
		}
		operationSet[operation] = struct{}{}
	}
	var missing []string
	for operation := range operationSet {
		if _, ok := policies[operation]; !ok {
			missing = append(missing, string(operation))
		}
	}
	var unknown []string
	for operation := range policies {
		if _, ok := operationSet[operation]; !ok {
			unknown = append(unknown, string(operation))
		}
	}
	if len(duplicates) > 0 || len(missing) > 0 || len(unknown) > 0 {
		sort.Strings(duplicates)
		sort.Strings(missing)
		sort.Strings(unknown)
		return operationAuthorizer{}, fmt.Errorf(
			"openapi operation policy mismatch: duplicate=%v missing=%v unknown=%v",
			duplicates,
			missing,
			unknown,
		)
	}
	copied := make(operationAuthorizer, len(policies))
	for operation, policy := range policies {
		copied[operation] = policy
	}
	return copied, nil
}

func generatedStrictOpenAPIOperations() []operationID {
	ifaceType := reflect.TypeOf((*openapi.StrictServerInterface)(nil)).Elem()
	operations := make([]operationID, 0, ifaceType.NumMethod())
	for i := range ifaceType.NumMethod() {
		operations = append(operations, operationID(ifaceType.Method(i).Name))
	}
	sort.Slice(operations, func(i, j int) bool {
		return operations[i] < operations[j]
	})
	return operations
}

func (s *Server) authorizeOperation(
	ctx context.Context,
	r *http.Request,
	policy operationPolicy,
) (context.Context, error) {
	if err := authorizeOperationPrincipal(ctx, policy.principal); err != nil {
		return nil, err
	}
	switch policy.scope.kind {
	case scopeKindNone, scopeKindCustom:
		return ctx, nil
	case scopeKindOrg:
		org, scopeErr := s.orgScope(ctx, r.PathValue("orgID"), policy.scope.action)
		if scopeErr != nil {
			return nil, *scopeErr
		}
		return withOrgScope(ctx, org), nil
	case scopeKindProject:
		scope, scopeErr := s.projectScope(
			ctx,
			r.PathValue("orgID"),
			r.PathValue("projectID"),
			policy.scope.action,
		)
		if scopeErr != nil {
			return nil, *scopeErr
		}
		return withProjectScope(ctx, scope), nil
	case scopeKindAgent:
		org, project, agent, scopeErr := s.agentScope(
			ctx,
			r.PathValue("orgID"),
			r.PathValue("projectID"),
			r.PathValue("agentID"),
			policy.scope.action,
		)
		if scopeErr != nil {
			return nil, *scopeErr
		}
		return withAgentScope(ctx, org, project, agent), nil
	case scopeKindMachine:
		machine, scopeErr := s.machineScope(ctx, r.PathValue("orgID"), r.PathValue("machineID"), policy.scope.action)
		if scopeErr != nil {
			return nil, *scopeErr
		}
		return withMachineScope(ctx, machine), nil
	default:
		return nil, apierror.FromCode(openapi.ErrorCodeInternalError, "unhandled operation scope")
	}
}

func authorizeOperationPrincipal(ctx context.Context, kind operationPrincipalKind) error {
	if kind == principalKindPublic {
		return nil
	}
	principal, ok := principalFromContext(ctx)
	if !ok {
		return apierror.FromCode(openapi.ErrorCodeForbidden, "forbidden")
	}
	if !isKnownPrincipalKind(kind) {
		return apierror.FromCode(openapi.ErrorCodeInternalError, "unhandled operation principal")
	}
	if !principalSatisfies(principal, kind) {
		return apierror.FromCode(openapi.ErrorCodeForbidden, "forbidden")
	}
	return nil
}

func isKnownPrincipalKind(kind operationPrincipalKind) bool {
	switch kind {
	case principalKindUser,
		principalKindAccount,
		principalKindBrowserSession,
		principalKindMachineDaemon,
		principalKindPublic:
		return true
	default:
		return false
	}
}

func principalSatisfies(principal identitystore.PrincipalRecord, kind operationPrincipalKind) bool {
	switch kind {
	case principalKindPublic:
		return true
	case principalKindUser:
		return principal.Type == identitystore.PrincipalTypeUser
	case principalKindAccount:
		return identitystore.IsAccountPrincipal(principal)
	case principalKindBrowserSession:
		return principal.Type == identitystore.PrincipalTypeUser && principal.BrowserSessionID != uuid.Nil
	case principalKindMachineDaemon:
		return principal.Type == identitystore.PrincipalTypeMachineDaemon
	default:
		return false
	}
}

type orgScopeContextKey struct{}
type projectScopeContextKey struct{}
type agentScopeContextKey struct{}
type machineScopeContextKey struct{}

type projectScopeRecord struct {
	org     identitystore.OrgRecord
	project identitystore.ProjectRecord
	roles   []string
}

type agentScopeRecord struct {
	org     identitystore.OrgRecord
	project identitystore.ProjectRecord
	agent   executionstore.AgentRecord
}

func withOrgScope(ctx context.Context, org identitystore.OrgRecord) context.Context {
	return context.WithValue(ctx, orgScopeContextKey{}, org)
}

func missingOperationScopeError(scope string) error {
	return apierror.FromCode(openapi.ErrorCodeInternalError, "missing "+scope+" operation scope")
}

func orgScopeFromContext(ctx context.Context) (identitystore.OrgRecord, error) {
	org, ok := ctx.Value(orgScopeContextKey{}).(identitystore.OrgRecord)
	if !ok || org.ID == uuid.Nil {
		return identitystore.OrgRecord{}, missingOperationScopeError("organization")
	}
	return org, nil
}

func withProjectScope(ctx context.Context, scope projectScopeRecord) context.Context {
	return context.WithValue(ctx, projectScopeContextKey{}, scope)
}

func projectScopeFromContext(ctx context.Context) (projectScopeRecord, error) {
	record, ok := ctx.Value(projectScopeContextKey{}).(projectScopeRecord)
	if !ok || record.org.ID == uuid.Nil || record.project.ID == uuid.Nil {
		return projectScopeRecord{}, missingOperationScopeError("project")
	}
	return record, nil
}

func withAgentScope(
	ctx context.Context,
	org identitystore.OrgRecord,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) context.Context {
	return context.WithValue(ctx, agentScopeContextKey{}, agentScopeRecord{org: org, project: project, agent: agent})
}

func agentScopeFromContext(ctx context.Context) (agentScopeRecord, error) {
	record, ok := ctx.Value(agentScopeContextKey{}).(agentScopeRecord)
	if !ok || record.org.ID == uuid.Nil || record.project.ID == uuid.Nil || record.agent.ID == uuid.Nil {
		return agentScopeRecord{}, missingOperationScopeError("agent")
	}
	return record, nil
}

func withMachineScope(ctx context.Context, machine executionstore.MachineRecord) context.Context {
	return context.WithValue(ctx, machineScopeContextKey{}, machine)
}

func machineScopeFromContext(ctx context.Context) (executionstore.MachineRecord, error) {
	machine, ok := ctx.Value(machineScopeContextKey{}).(executionstore.MachineRecord)
	if !ok || machine.ID == uuid.Nil {
		return executionstore.MachineRecord{}, missingOperationScopeError("machine")
	}
	return machine, nil
}
