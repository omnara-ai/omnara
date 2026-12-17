package tools

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/processaction"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestResolveRunCommandRequestKeepsShellIntentUnresolved(t *testing.T) {
	cases := []struct {
		name     string
		input    json.RawMessage
		command  string
		selector processcmd.ShellSelector
		waitMs   int
		ioMode   processcmd.IOMode
	}{
		{
			name:     "default",
			input:    json.RawMessage(`{"command":"echo ok"}`),
			command:  "echo ok",
			selector: "default",
			ioMode:   "pipe",
		},
		{
			name:     "sh",
			input:    json.RawMessage(`{"command":"echo ok","shell":"sh","wait_ms":5}`),
			command:  "echo ok",
			selector: "sh",
			waitMs:   5,
			ioMode:   "pipe",
		},
		{
			name:     "bash",
			input:    json.RawMessage(`{"command":"echo ok","shell":"bash"}`),
			command:  "echo ok",
			selector: "bash",
			ioMode:   "pipe",
		},
		{
			name:     "zsh",
			input:    json.RawMessage(`{"command":"echo ok","shell":"zsh"}`),
			command:  "echo ok",
			selector: "zsh",
			ioMode:   "pipe",
		},
		{
			name:     "pwsh",
			input:    json.RawMessage(`{"command":"Write-Output ok","shell":"pwsh"}`),
			command:  "Write-Output ok",
			selector: "pwsh",
			ioMode:   "pipe",
		},
		{
			name:     "powershell",
			input:    json.RawMessage(`{"command":"Write-Output ok","shell":"powershell"}`),
			command:  "Write-Output ok",
			selector: "powershell",
			ioMode:   "pipe",
		},
		{
			name:     "cmd",
			input:    json.RawMessage(`{"command":"dir","shell":"cmd"}`),
			command:  "dir",
			selector: "cmd",
			ioMode:   "pipe",
		},
		{
			name:     "pty",
			input:    json.RawMessage(`{"command":"echo ok","io_mode":"pty"}`),
			command:  "echo ok",
			selector: "default",
			ioMode:   "pty",
		},
		{
			name:     "max wait",
			input:    json.RawMessage(`{"command":"make test","wait_ms":30000}`),
			command:  "make test",
			selector: "default",
			waitMs:   processaction.MaxWaitMilliseconds,
			ioMode:   "pipe",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := resolveRunCommandRequest(tc.input)
			require.NoError(t, err, "resolve run_command")
			wantWait := tc.waitMs
			if wantWait == 0 {
				wantWait = processaction.DefaultCommandWaitMilliseconds
			}
			require.Equal(t, tc.command, resolved.Command, "unexpected resolution: %+v", resolved)
			require.Equal(t, tc.selector, resolved.Selector, "unexpected resolution: %+v", resolved)
			require.Equal(t, wantWait, resolved.WaitMs, "unexpected resolution: %+v", resolved)
			require.Equal(t, tc.ioMode, resolved.IOMode, "unexpected resolution: %+v", resolved)
		})
	}
}

func TestResolveRunCommandRequestAllowsZeroWait(t *testing.T) {
	t.Parallel()
	resolved, err := resolveRunCommandRequest(json.RawMessage(`{"command":"make test","wait_ms":0}`))
	require.NoError(t, err, "zero wait resolution = %+v", resolved)
	require.Equal(t, 0, resolved.WaitMs, "zero wait resolution = %+v", resolved)
}

func TestResolveRunCommandRequestRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		raw  json.RawMessage
		want string
	}{
		{name: "bad json", raw: json.RawMessage(`{"command":`), want: "parse run_command request"},
		{name: "empty command", raw: json.RawMessage(`{"command":"  "}`), want: "command is required"},
		{name: "unknown field", raw: json.RawMessage(`{"command":"echo ok","timeout_seconds":5}`), want: "unknown field"},
		{
			name: "null machine ID",
			raw:  json.RawMessage(`{"command":"echo ok","machine_id":null}`),
			want: "machine_id cannot be null",
		},
		{
			name: "unsupported selector",
			raw:  json.RawMessage(`{"command":"echo ok","shell":"/tmp/run"}`),
			want: "unsupported shell selector",
		},
		{
			name: "uppercase selector",
			raw:  json.RawMessage(`{"command":"echo ok","shell":"BASH"}`),
			want: "unsupported shell selector",
		},
		{
			name: "space padded selector",
			raw:  json.RawMessage(`{"command":"echo ok","shell":" sh "}`),
			want: "leading or trailing whitespace",
		},
		{
			name: "blank selector",
			raw:  json.RawMessage(`{"command":"echo ok","shell":"  "}`),
			want: "shell selector cannot be blank",
		},
		{
			name: "null selector",
			raw:  json.RawMessage(`{"command":"echo ok","shell":null}`),
			want: "shell selector cannot be null",
		},
		{name: "nul command", raw: json.RawMessage("{\"command\":\"echo \\u0000\"}"), want: "NUL"},
		{
			name: "nul cwd",
			raw:  json.RawMessage("{\"command\":\"echo ok\",\"cwd\":\"/tmp\\u0000x\"}"),
			want: "cwd cannot contain NUL",
		},
		{name: "negative wait", raw: json.RawMessage(`{"command":"echo ok","wait_ms":-1}`), want: "wait_ms must be non-negative"},
		{name: "null wait", raw: json.RawMessage(`{"command":"echo ok","wait_ms":null}`), want: "wait_ms cannot be null"},
		{name: "huge wait", raw: json.RawMessage(`{"command":"echo ok","wait_ms":30001}`), want: "wait_ms must be at most"},
		{name: "null io mode", raw: json.RawMessage(`{"command":"echo ok","io_mode":null}`), want: "io_mode cannot be null"},
		{
			name: "unsupported io mode",
			raw:  json.RawMessage(`{"command":"echo ok","io_mode":"raw"}`),
			want: "unsupported io_mode",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveRunCommandRequest(tc.raw)
			require.Error(t, err, "expected")
			require.Contains(t, err.Error(), tc.want, "expected")
		})
	}
}

func TestToolCallApprovalPinsResolvedMachineBinding(t *testing.T) {
	call := model.ToolCall{ID: "call_1", Name: "run_command", Input: json.RawMessage(`{"command":"pwd"}`)}
	resolved, err := resolveRunCommandRequest(call.Input)
	require.NoError(t, err, "resolve command")
	bindingID := uuid.UUID{1}
	authorizationInput, err := runCommandAuthorizationInput(bindingID, resolved)
	require.NoError(t, err, "build command authorization")
	authorization, err := toolpermission.NewAuthorization(call.Name, authorizationInput)
	require.NoError(t, err, "permission authorization")
	selection := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	mode, ok := toolpermission.FindMode(toolpermission.CommonModeDescriptors(), selection.Mode)
	require.True(t, ok, "always_ask descriptor missing")
	value, err := toolpermission.NewAllowDenyForm("Permission requested for run_command", nil)
	require.NoError(t, err, "permission interaction form")
	request, err := toolpermission.NewRequest(mode, selection, authorization, value)
	require.NoError(t, err, "permission request")
	requestJSON, err := json.Marshal(request)
	require.NoError(t, err, "marshal permission request")
	action := executionstore.AgentInteractionRecord{
		ToolCallID:      uuid.Nil,
		ProviderCallID:  "call_1",
		InteractionKind: "permission",
		Request:         requestJSON,
	}
	require.True(t, toolCallPermissionMatches(action, call, uuid.Nil, selection), "expected raw tool approval to match")
	require.True(t, toolCallAuthorizationMatches(action, call, uuid.Nil, selection,
		authorizationInput), "expected approved machine binding to match authorization input")
	otherBindingInput, err := runCommandAuthorizationInput(uuid.UUID{2}, resolved)
	require.NoError(t, err, "build command authorization for another binding")
	require.False(t, toolCallAuthorizationMatches(action, call, uuid.Nil, selection,
		otherBindingInput), "expected a different machine binding to reject authorization input")
}

func TestRunCommandExecutionSpecGivesOnlyPTYStdin(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		noStdin bool
	}{
		{name: "pipe", input: `{"command":"apt-get install jq"}`, noStdin: true},
		{name: "pty", input: `{"command":"python3","io_mode":"pty"}`, noStdin: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := resolveRunCommandRequest(json.RawMessage(tc.input))
			require.NoError(t, err, "resolve run_command")
			spec := resolved.executionSpec()
			require.Equal(t, tc.noStdin, spec.Shell.NoStdin, "no_stdin")
			require.NoError(t, spec.ValidateLocal(), "validate spec")
		})
	}
}

func TestProcessHasNoStdinTrustsOnlySupervisorsThatHonorIt(t *testing.T) {
	noStdin := processcmd.ForShell("apt-get install foo", processcmd.ShellDefault, processcmd.IOModePipe)
	noStdin.Shell.NoStdin = true
	withStdin := processcmd.ForShell("python3", processcmd.ShellDefault, processcmd.IOModePipe)
	current := processaction.OutputWindowDaemonVersion
	for _, test := range []struct {
		name          string
		spec          processcmd.ExecutionSpec
		daemonVersion string
		accepted      bool
		want          bool
	}{
		{name: "current supervisor", spec: noStdin, daemonVersion: current, accepted: true, want: true},
		{name: "queued on current daemon", spec: noStdin, daemonVersion: current, want: true},
		{name: "queued with no daemon connected", spec: noStdin, want: true},
		{name: "released supervisor keeps stdin", spec: noStdin, daemonVersion: "0.2.14", accepted: true},
		{name: "supervisor from before versions were recorded", spec: noStdin, accepted: true},
		{name: "stdin requested", spec: withStdin, daemonVersion: current, accepted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			execution := executionstore.ProcessExecution{
				Spec: test.spec, DaemonVersion: test.daemonVersion, Accepted: test.accepted,
			}
			require.Equal(t, test.want, processHasNoStdin(execution), "processHasNoStdin")
		})
	}
}
