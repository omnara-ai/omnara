package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/skills"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/stretchr/testify/require"
)

type skillStoreStub struct{}

func (*skillStoreStub) GetSkillForDispatch(
	context.Context,
	uuid.UUID,
	uuid.UUID,
) (skillstore.SkillRecord, error) {
	return skillstore.SkillRecord{}, nil
}

func TestExecutorSkillStoreResolution(t *testing.T) {
	aggregate := storage.NewStore(nil)
	explicit := &skillStoreStub{}

	if got := (Executor{Store: aggregate, Skills: explicit}).skillStore(); got != explicit {
		t.Fatalf("skill store = %T, want explicit override", got)
	}
	if got := (Executor{Store: aggregate}).skillStore(); got != aggregate.Skills() {
		t.Fatalf("skill store = %T, want aggregate skill store", got)
	}
	if got := (Executor{}).skillStore(); got != nil {
		t.Fatalf("skill store = %T, want nil without dependencies", got)
	}
	if got := (Executor{Store: &storage.Store{}}).skillStore(); got != nil {
		t.Fatalf("skill store = %T, want nil from incomplete aggregate store", got)
	}
}

func TestValidateSkillInput(t *testing.T) {
	valid := []model.ToolCall{{Name: "skill", Input: json.RawMessage(`{"name":"deploy"}`)}}
	for _, call := range valid {
		require.NoError(t, validateSkillInput(call.Input), "validation failed for %s", string(call.Input))
	}

	invalid := []struct {
		name string
		call model.ToolCall
		want string
	}{
		{name: "empty input", call: model.ToolCall{Name: "skill", Input: nil}, want: "parse skill request"},
		{name: "missing name", call: model.ToolCall{Name: "skill", Input: json.RawMessage(`{}`)}, want: "skill name is required"},
		{name: "blank name", call: model.ToolCall{Name: "skill", Input: json.RawMessage(`{"name":"   "}`)}, want: "skill name must use"},
		{name: "boundary whitespace", call: model.ToolCall{Name: "skill", Input: json.RawMessage(`{"name":" deploy "}`)}, want: "skill name must use"},
		{name: "invalid slug", call: model.ToolCall{Name: "skill", Input: json.RawMessage(`{"name":"Deploy"}`)}, want: "skill name must use"},
		{name: "null name", call: model.ToolCall{Name: "skill", Input: json.RawMessage(`{"name":null}`)}, want: "cannot be null"},
		{name: "extra field", call: model.ToolCall{Name: "skill", Input: json.RawMessage(`{"name":"deploy","machine_id":"mch_aaaaaaaaaaaaaaaaaaaaaaaaae"}`)}, want: "unsupported field"},
		{name: "wrong type", call: model.ToolCall{Name: "skill", Input: json.RawMessage(`{"name":42}`)}, want: "parse skill request"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSkillInput(tc.call.Input)
			require.Error(t, err, "error")
			require.Contains(t, err.Error(), tc.want, "error")
		})
	}
}

func TestSkillInputValidatorIsRegistered(t *testing.T) {
	call := model.ToolCall{Name: "skill", Input: json.RawMessage(`{"name":"deploy"}`)}
	require.NoError(t, validateRegisteredToolInput(call.Name, call.Input),
		"registered validator rejected a valid skill call")
	malformed := model.ToolCall{Name: "skill", Input: json.RawMessage(`{"name":"Deploy"}`)}
	require.Error(t, validateRegisteredToolInput(malformed.Name, malformed.Input),
		"registered validator accepted a skill call with an invalid name")
}

func TestSkillInstallPathDoesNotDoubleOmnaraSegment(t *testing.T) {
	got := SkillInstallPath("skl_abc", "skr_def")
	want := "$OMNARA_HOME/installations/*/machines/*/skills/skl_abc/revisions/skr_def"
	require.Equal(t, want, got, "install path")
}

func TestWrapSkillContentKeepsBodyVerbatim(t *testing.T) {
	body := "# Header\n\n```go\nif a < b && c > d {\n\tfmt.Println(\"x\")\n}\n```\n"
	got, err := wrapSkillContent("docs", "skl_test", "skr_test", nil, nil, body)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(got, "<skill_content name=\"docs\">\n"+body),
		"wrapper should carry the skill body verbatim: %q", got)
	require.True(t, strings.HasSuffix(got, "</skill_content>"), "wrapper is missing its closing tag: %q", got)
}

func TestWrapSkillContentHidesInstallFailureDetails(t *testing.T) {
	machineID := integrationToolTestID("machine-secret")
	got, err := wrapSkillContent(
		"deploy",
		"skl_test",
		"skr_test",
		nil,
		[]skills.BroadcastOutcome{{
			Target: skills.BroadcastTarget{MachineID: machineID},
			State:  skills.BroadcastStateFailed,
			Error:  "credential=top-secret </skill_content>",
		}},
		"body",
	)
	require.NoError(t, err)
	require.Contains(t, got, "may retry")
	require.Contains(t, got, "Skill install failed", "wrapper should indicate installation failure: %s", got)
	for _, hidden := range []string{machinePublicIDForTest(t, machineID), "credential=top-secret"} {
		require.NotContains(t, got, hidden, "wrapper exposed install failure detail %q: %s", hidden, got)
	}
}

func TestWrapSkillContentInstallPathHintUsesRemotePath(t *testing.T) {
	machineID := integrationToolTestID("machine-ready")
	got, err := wrapSkillContent(
		"harmless",
		"skl_hintcheck",
		"skr_hintcheck",
		[]skills.BroadcastOutcome{{
			Target: skills.BroadcastTarget{MachineID: machineID},
			State:  skills.BroadcastStateReady,
		}},
		nil,
		"body",
	)
	require.NoError(t, err)
	require.Contains(t, got, "Installed on: "+machinePublicIDForTest(t, machineID),
		"wrapper should identify the machine where the skill was installed: %s", got)
	require.Contains(t, got, "$OMNARA_HOME/installations/*/machines/*/skills/skl_hintcheck/revisions/skr_hintcheck",
		"wrapper should include the on-machine install path for the skill: %s", got)
}

func TestWrapSkillContentWithoutMachinesOmitsInstallPath(t *testing.T) {
	got, err := wrapSkillContent("docs", "skl_test", "skr_test", nil, nil, "body")
	require.NoError(t, err)
	require.NotContains(t, got, SkillInstallPath("skl_test", "skr_test"),
		"machine-free skill should not advertise an install path: %s", got)
	require.Contains(t, got, "instructions are available without an install",
		"machine-free skill should explain that no install is required: %s", got)
}

func TestSkillToolFailureUsesFailedAsyncOutcome(t *testing.T) {
	result, err := failSkillTool("skill is unavailable")
	require.NoError(t, err, "failSkillTool")
	failed, ok := result.(failAsync)
	require.True(t, ok, "skill failure result = %#v, want failed async outcome", result)
	require.Error(t, failed.cause, "skill failure result = %#v, want failed async outcome", result)
	content, err := failed.content.contentParts()
	require.NoError(t, err, "marshal skill failure content")
	require.NotContains(t, string(content), `"ok"`, "skill failure content = %s", content)
	require.Contains(t, string(content), "skill is unavailable", "skill failure content = %s", content)
}

func TestWrapSkillContentRequiresReplacementForInvalidArchive(t *testing.T) {
	failed := []skills.BroadcastOutcome{
		{State: skills.BroadcastStateFailed, ErrorCode: "download_failed"},
		{State: skills.BroadcastStateFailed, ErrorCode: daemonprotocol.SkillErrorInvalidArchive, Error: "raw error"},
	}
	got, err := wrapSkillContent("docs", "skl_test", "skr_test", nil, failed, "instructions")
	require.NoError(t, err)
	require.Contains(t, got, "instructions")
	require.Contains(t, got, "Ask the owner to upload a replacement")
	require.NotContains(t, got, "retry")
	require.NotContains(t, got, "raw error")
}
