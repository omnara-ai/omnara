package orglifecycle

import (
	_ "embed"
	"encoding/json"
	"errors"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
)

const AssistantDefinitionVersion int32 = 1

//go:embed assistant_preset.yaml
var assistantPreset string

func editAssistantSource(
	format agentconfig.SourceFormat, source string, model modelstore.ConfiguredModelSummaryRecord,
	edits ...agentconfig.Edit,
) (agentconfig.EditResult, error) {
	provider, err := json.Marshal(model.ProviderConfigName)
	if err != nil {
		return agentconfig.EditResult{}, err
	}
	name, err := json.Marshal(model.Name)
	if err != nil {
		return agentconfig.EditResult{}, err
	}
	return agentconfig.ApplyEdits(format, source, append(edits,
		agentconfig.Edit{Type: "set", Path: "/model/provider_config", Value: provider},
		agentconfig.Edit{Type: "set", Path: "/model/name", Value: name},
	))
}

func applyAssistantPreset(
	format agentconfig.SourceFormat, source string, model modelstore.ConfiguredModelSummaryRecord,
) (agentconfig.EditResult, error) {
	fields, _, err := agentconfig.SplitAssistantFields(agentconfig.SourceFormatYAML, []byte(assistantPreset))
	if err != nil {
		return agentconfig.EditResult{}, err
	}
	return editAssistantSource(format, source, model,
		agentconfig.Edit{Type: "set", Path: "/instruction", Value: fields["instruction"]},
		agentconfig.Edit{Type: "set", Path: "/tools", Value: fields["tools"]},
	)
}

func compileAssistantPreset(
	model modelstore.ConfiguredModelSummaryRecord,
) (agentconfig.Result, error) {
	edited, err := editAssistantSource(agentconfig.SourceFormatYAML, assistantPreset, model)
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
