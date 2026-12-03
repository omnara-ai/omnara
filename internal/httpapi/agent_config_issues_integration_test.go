//go:build integration

package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestCreateAgentConfigValidatesAgentRecipients(t *testing.T) {
	t.Parallel()
	handler := newIntegrationServer(openIntegrationDB(t, t.Context()))
	project := bootstrapPublicHTTPProject(t, handler, "recipients")
	other := bootstrapPublicHTTPProject(t, handler, "foreign-recipients")
	profile := createPublicHTTPAgent(t, handler, project, "unused-profile", project.AdminToken)
	profileID := testutil.RequireType[string](t, profile["id"])
	launch := func(p publicHTTPProject, name string) map[string]any {
		t.Helper()
		result := launchPublicHTTPAgent(t, handler, p, name, p.AdminToken, http.StatusCreated)
		return testutil.RequireType[map[string]any](t, result["agent"])
	}
	activeID := testutil.RequireType[string](t, launch(project, "recipient")["id"])
	parent, err := project.Store.Execution().GetAgentInProject(t.Context(), project.ProjectUUID,
		mustPublicHTTPID(t, publicid.KindAgent, activeID))
	require.NoError(t, err)
	child := spawnHTTPSubagentForTest(t, t.Context(), project.Store, parent, parent.CurrentConfigID, "child", "worker")
	foreign := launch(other, "foreign")
	const base = "instruction: Coordinate.\nmodel: {provider_config: openai-prod, name: gpt-test}\nagents:\n"
	valid := fmt.Sprintf("  agent_ids: [%s]\n  agent_profile_ids: [%s]\n", activeID, profileID)
	createPublicHTTPAgentConfig(t, handler, project, "", "yaml", base+valid, project.AdminToken, http.StatusCreated)

	unknownAgent := testPublicID(t, publicid.KindAgent, httpTestID("missing-recipient"))
	unknownProfile := testPublicID(t, publicid.KindAgentProfile, httpTestID("missing-profile"))
	for _, tc := range []struct{ name, field, first, invalid string }{
		{"missing agent", "agent_ids", activeID, unknownAgent},
		{"foreign agent", "agent_ids", activeID, testutil.RequireType[string](t, foreign["id"])},
		{"subagent", "agent_ids", activeID, testPublicID(t, publicid.KindAgent, child.ID)},
		{"missing profile", "agent_profile_ids", profileID, unknownProfile},
		{"foreign profile", "agent_profile_ids", profileID, testutil.RequireType[string](t, foreign["agent_profile_id"])},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := base + fmt.Sprintf("  %s: [%s, %s]\n", tc.field, tc.first, tc.invalid)
			response := createPublicHTTPAgentConfig(
				t, handler, project, "", "yaml", source, project.AdminToken, http.StatusBadRequest,
			)
			issues := testutil.RequireType[[]any](t, response["issues"])
			require.Len(t, issues, 1)
			issue := testutil.RequireType[map[string]any](t, issues[0])
			require.Equal(t, "/agents/"+tc.field+"/1", issue["path"])
			require.Equal(t, float64(4), issue["line"])
			require.Contains(t, issue["message"], "in this project")
		})
	}
	archivedID := testutil.RequireType[string](t, launch(project, "archived-recipient")["id"])
	requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/agents/"+archivedID+"/archive",
		"", "archive-recipient", http.StatusOK, authHeaders(project.AdminToken))
	source := fmt.Sprintf(`{"instruction":"Coordinate.","model":{"provider_config":"openai-prod","name":"gpt-test"},`+
		`"agents":{"agent_ids":[%q]}}`, archivedID)
	response := createPublicHTTPAgentConfig(
		t, handler, project, "", "json", source, project.AdminToken, http.StatusBadRequest,
	)
	issues := testutil.RequireType[[]any](t, response["issues"])
	require.Len(t, issues, 1)
	issue := testutil.RequireType[map[string]any](t, issues[0])
	require.Equal(t, "/agents/agent_ids/0", issue["path"])
	require.Contains(t, issue["message"], "archived")
}

func TestCreateAgentConfigReportsFieldLevelIssues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "agent-config-issues")

	response := createPublicHTTPAgentConfig(
		t,
		handler,
		project,
		"agent-config-issues-schema",
		"yaml",
		"instruction: Help.\nmodel:\n  provider_config: openai-prod\ntools:\n  run_command:\n    enabled: \"yes\"\n",
		project.AdminToken,
		http.StatusBadRequest,
	)
	if response["code"] != "invalid_request" {
		t.Fatalf("code = %v, want invalid_request", response["code"])
	}
	issues, ok := response["issues"].([]any)
	if !ok || len(issues) != 2 {
		t.Fatalf("issues = %v, want two issues", response["issues"])
	}
	first := testutil.RequireType[map[string]any](t, issues[0])
	if first["path"] != "/model/name" || first["line"] != float64(2) || first["column"] != float64(1) {
		t.Fatalf("first issue = %v, want /model/name at 2:1", first)
	}
	second := testutil.RequireType[map[string]any](t, issues[1])
	if second["path"] != "/tools/run_command/enabled" || second["line"] != float64(6) {
		t.Fatalf("second issue = %v, want /tools/run_command/enabled on line 6", second)
	}

	unknownModel := createPublicHTTPAgentConfig(
		t,
		handler,
		project,
		"agent-config-issues-model",
		"yaml",
		"instruction: Help.\nmodel:\n  provider_config: openai-prod\n  name: no-such-model\n",
		project.AdminToken,
		http.StatusBadRequest,
	)
	modelIssues, ok := unknownModel["issues"].([]any)
	if !ok || len(modelIssues) != 1 {
		t.Fatalf("issues = %v, want one issue", unknownModel["issues"])
	}
	modelIssue := testutil.RequireType[map[string]any](t, modelIssues[0])
	if modelIssue["path"] != "/model/name" || modelIssue["line"] != float64(4) {
		t.Fatalf("model issue = %v, want /model/name on line 4", modelIssue)
	}

	syntax := createPublicHTTPAgentConfig(
		t,
		handler,
		project,
		"agent-config-issues-syntax",
		"yaml",
		"instruction: Help.\nmodel:\n  provider_config: openai-prod\n  name: [\n",
		project.AdminToken,
		http.StatusBadRequest,
	)
	syntaxIssues, ok := syntax["issues"].([]any)
	if !ok || len(syntaxIssues) != 1 {
		t.Fatalf("issues = %v, want one issue", syntax["issues"])
	}
	syntaxIssue := testutil.RequireType[map[string]any](t, syntaxIssues[0])
	if syntaxIssue["path"] != "" || syntaxIssue["line"] != float64(4) {
		t.Fatalf("syntax issue = %v, want root issue on line 4", syntaxIssue)
	}
}
