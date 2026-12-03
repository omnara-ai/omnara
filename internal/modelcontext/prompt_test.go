package modelcontext

import (
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func TestDefaultSystemPromptUsesProductVocabulary(t *testing.T) {
	prompt := DefaultSystemPrompt()
	for _, forbidden := range []string{"owned coding-agent harness", "owned harness", "runtime authority"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("system prompt leaked implementation vocabulary %q: %s", forbidden, prompt)
		}
	}
	if !strings.Contains(prompt, "autonomous agent") {
		t.Fatalf("system prompt missing product identity: %s", prompt)
	}
	for _, forbidden := range []string{"run_command", "write_process", "read_process", "stop_process", "machine"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("system prompt claimed unavailable capability %q: %s", forbidden, prompt)
		}
	}
}

func TestCapabilityGuidanceNamesOnlyEnabledTools(t *testing.T) {
	tests := []struct {
		name                  string
		specs                 []ToolSpec
		gitCredentials        bool
		programmaticToolCalls bool
		want                  []string
		forbidden             []string
	}{
		{
			name:      "no tools",
			forbidden: []string{"run_command", "write_process", "read_process", "stop_process", "machine"},
		},
		{
			name:      "command only",
			specs:     []ToolSpec{{Type: toolcatalog.ToolTypeBuiltIn, Name: toolcatalog.ToolNameRunCommand}},
			want:      []string{"daemon-backed machine", "run_command"},
			forbidden: []string{"write_process", "read_process", "stop_process", "github.com", "omnarad call"},
		},
		{
			name:           "command with git credentials",
			specs:          []ToolSpec{{Type: toolcatalog.ToolTypeBuiltIn, Name: toolcatalog.ToolNameRunCommand}},
			gitCredentials: true,
			want: []string{
				"run_command", "Git and `gh` commands", "authenticated to github.com", "don't cover SSH remotes.",
			},
		},
		{
			name: "process controls",
			specs: []ToolSpec{
				{Type: toolcatalog.ToolTypeBuiltIn, Name: toolcatalog.ToolNameWriteProcess},
				{Type: toolcatalog.ToolTypeBuiltIn, Name: toolcatalog.ToolNameReadProcess},
				{Type: toolcatalog.ToolTypeBuiltIn, Name: toolcatalog.ToolNameStopProcess},
			},
			want:      []string{"write_process", "read_process", "stop_process"},
			forbidden: []string{"run_command", "daemon-backed machine"},
		},
		{
			name: "command with programmatic tool calls",
			specs: []ToolSpec{
				{Name: toolcatalog.ToolNameRunCommand, Type: toolcatalog.ToolTypeBuiltIn},
				{Name: toolcatalog.ToolNameStorageList, Type: toolcatalog.ToolTypeBuiltIn, Deferred: true, CodeMode: true},
			},
			programmaticToolCalls: true,
			want: []string{"`omnarad call`", "call tool_search", "call storage_list",
				"def call(tool, **tool_input)"},
			forbidden: []string{"web_search", "storage_read"},
		},
		{
			name: "custom storage tool keeps its own inputs",
			specs: []ToolSpec{
				{Name: "run_command", Type: toolcatalog.ToolTypeBuiltIn},
				{Name: "storage_list", Type: toolcatalog.ToolTypeCustom, CodeMode: true},
			},
			programmaticToolCalls: true,
			want:                  []string{"omnarad call tool_search"}, forbidden: []string{"omnarad call storage_list"},
		},
		{
			name:                  "programmatic tool calls without command",
			specs:                 []ToolSpec{{Name: toolcatalog.ToolNameStorageList, Type: toolcatalog.ToolTypeBuiltIn}},
			programmaticToolCalls: true,
			forbidden:             []string{"omnarad call"},
		},
		{
			name:           "git credentials without command",
			gitCredentials: true,
			forbidden:      []string{"run_command", "github.com"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var contract agentconfig.RuntimeContract
			if test.gitCredentials {
				contract.GitCredentials = &agentconfig.GitCredentialsCompiled{}
			}
			if test.programmaticToolCalls {
				contract.CodeMode = &agentconfig.CodeModeCompiled{Enabled: true}
			}
			prompt := capabilityGuidance(test.specs, contract)
			for _, want := range test.want {
				if !strings.Contains(prompt, want) {
					t.Fatalf("capability guidance missing %q: %s", want, prompt)
				}
			}
			for _, forbidden := range test.forbidden {
				if strings.Contains(prompt, forbidden) {
					t.Fatalf("capability guidance claimed unavailable capability %q: %s", forbidden, prompt)
				}
			}
		})
	}
}
