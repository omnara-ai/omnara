package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"math"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

type inputMeasurement struct {
	source *modelcontext.Message
	tokens int
}

func latestInputMeasurement(client Client, bundle modelcontext.Bundle) inputMeasurement {
	if bundle.AgentConfigID == uuid.Nil || bundle.ConfiguredModelRevisionID == uuid.Nil {
		return inputMeasurement{}
	}
	for i := len(bundle.Messages) - 1; i >= 0; i-- {
		candidate := &bundle.Messages[i]
		if candidate.Role != modelprotocol.RoleAssistant || candidate.StopReason == modelenvelope.StopReasonError {
			continue
		}
		candidateUsage := modelenvelope.NormalizeUsage(candidate.Usage)
		if !candidateUsage.InputTokens.Reported || candidateUsage.InputTokens.Count <= 0 ||
			candidate.InputEventSequence <= 0 || candidate.InputEventSequence >= candidate.Sequence ||
			candidate.InputFingerprint == "" ||
			candidate.AgentConfigID != bundle.AgentConfigID ||
			candidate.ConfiguredModelRevisionID != bundle.ConfiguredModelRevisionID {
			continue
		}
		identity := candidate.ProviderReplaySource
		if identity.RequestedProviderModelSlug != client.RequestedProviderModelSlug() ||
			identity.APIFormat != client.APIFormat() || identity.APIVariant != client.ModelAPIVariant() {
			continue
		}
		if checkpoint := bundle.ContextCheckpoint; checkpoint != nil &&
			(checkpoint.Sequence == 0 || checkpoint.Sequence > candidate.InputEventSequence) {
			continue
		}
		return inputMeasurement{source: candidate, tokens: candidateUsage.InputTokens.Count}
	}
	return inputMeasurement{}
}

// A validated measurement yields reported + current - previous, where
// previous is nonnegative. If even reported + current fits with the full
// output allowance, neither validation outcome can change the request.
func (m inputMeasurement) guaranteedFit(window modelcontext.ModelWindow, maxOutput, current int) bool {
	window.OutputReserveTokens = max(window.OutputReserveTokens, maxOutput)
	// Subtract from the limit to avoid overflowing on a large reported count.
	return current > 0 && m.tokens <= window.UsableInputTokens()-current
}

func (m inputMeasurement) apply(ctx context.Context, prepared *PreparedRequest, client Client, input PrepareInput) {
	if m.source == nil || prepared.MediaOmissions.PrunedForBudget() {
		return
	}
	source, measuredTokens := m.source, m.tokens
	bundle := input.Context
	prefix := bundle
	prefix.OutputNoProgressRetries = source.OutputNoProgressRetries
	prefix.InputEventSequence = source.InputEventSequence
	prefix.Messages = nil
	prefix.ToolResults = nil
	for _, message := range bundle.Messages {
		if message.Sequence <= source.InputEventSequence {
			prefix.Messages = append(prefix.Messages, message)
		}
	}
	for _, result := range bundle.ToolResults {
		if result.ResultEventSequence <= source.InputEventSequence {
			prefix.ToolResults = append(prefix.ToolResults, result)
		} else if result.SourceEventSequence <= source.InputEventSequence {
			return
		}
	}
	input.Context = prefix
	previous, err := client.Project(ctx, input)
	if err != nil || previous.InputFingerprint != source.InputFingerprint {
		return
	}
	currentTokens, previousTokens := prepared.InputTokenEstimate, previous.InputTokenEstimate
	if currentTokens < 0 || previousTokens < 0 {
		return
	}
	delta := currentTokens - previousTokens
	if (delta > 0 && measuredTokens > math.MaxInt-delta) ||
		(delta < 0 && measuredTokens <= -delta) {
		return
	}
	for _, media := range previous.RenderedMedia {
		if media.MultiModelEstimate && measuredTokens < previousTokens {
			return
		}
	}
	prepared.InputTokenEstimate = measuredTokens + delta
	prepared.UsesProviderInputUsage = true
}

func RequestInputFingerprint(body json.RawMessage, endpoint string) (string, error) {
	canonical, err := jsontext.AppendFormat(make([]byte, 0, len(body)), body,
		jsontext.ReorderRawObjects(true), jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
	if err != nil {
		return "", err
	}
	d := jsontext.NewDecoder(bytes.NewBuffer(canonical))
	startObject, err := d.ReadToken()
	if err != nil {
		return "", err
	}
	if startObject.Kind() != '{' {
		return "", errors.New("model request must be a JSON object")
	}
	digest := sha256.New()
	digest.Write([]byte("model-input-v2\x00"))
	digest.Write([]byte(endpoint))
	digest.Write([]byte{0, '{'})
	first := true
	for d.PeekKind() != '}' {
		start := d.InputOffset()
		key, err := d.ReadToken()
		if err != nil {
			return "", err
		}
		name := key.String()
		valueStart := d.InputOffset() + 1
		if err := d.SkipValue(); err != nil {
			return "", err
		}
		switch name {
		case "max_tokens", "max_output_tokens", "max_completion_tokens":
			continue
		}
		field := bytes.TrimPrefix(canonical[start:d.InputOffset()], []byte{','})
		if name == "generation_config" {
			config, err := withoutOutputLimit(canonical[valueStart:d.InputOffset()])
			if err != nil {
				return "", err
			}
			if config == nil {
				continue
			}
			field = append([]byte(`"generation_config":`), config...)
		}
		if !first {
			digest.Write([]byte{','})
		}
		first = false
		digest.Write(field)
	}
	digest.Write([]byte{'}'})
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// withoutOutputLimit removes the output allowance that Gemini nests in
// generation_config. It returns nil when the config holds nothing else.
func withoutOutputLimit(raw json.RawMessage) (json.RawMessage, error) {
	if !bytes.HasPrefix(raw, []byte("{")) {
		return raw, nil
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	if _, found := config["max_output_tokens"]; !found {
		return raw, nil
	}
	delete(config, "max_output_tokens")
	if len(config) == 0 {
		return nil, nil
	}
	return json.Marshal(config)
}
