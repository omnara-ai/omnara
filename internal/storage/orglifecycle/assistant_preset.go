package orglifecycle

import (
	_ "embed"
	"encoding/json"
	"errors"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
)

const AssistantDefinitionVersion int32 = 3

//go:embed assistant_preset.yaml
var assistantPreset string

func compileAssistantPreset(
	model modelstore.ConfiguredModelSummaryRecord,
) (agentconfig.Result, error) {
	selected, err := json.Marshal(agentconfig.AgentConfigModelSource{
		ProviderConfig: model.ProviderConfigName,
		Name:           model.Name,
	})
	if err != nil {
		return agentconfig.Result{}, err
	}
	edited, err := agentconfig.ApplyEdits(agentconfig.SourceFormatYAML, assistantPreset, []agentconfig.Edit{
		{Type: "set", Path: "/model", Value: selected},
	})
	if err != nil {
		return agentconfig.Result{}, err
	}
	return agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(edited.Source), agentconfig.CompileOptions{
		ResolveModelSelection: func(provider, name string) (agentconfig.ResolvedModelSelection, error) {
			if provider != model.ProviderConfigName || name != model.Name {
				return agentconfig.ResolvedModelSelection{}, errors.New("unexpected assistant model reference")
			}
			supportsTools := true
			return agentconfig.ResolvedModelSelection{ConfiguredModelID: model.ID, SupportsTools: &supportsTools}, nil
		},
	})
}
