package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"math"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func applyRequestInputMeasurement(
	ctx context.Context,
	prepared *PreparedRequest,
	client Client,
	input PrepareInput,
) {
	bundle := input.Context
	var source *modelcontext.Message
	var usage modelenvelope.Usage
	// Select the newest compatible measurement, then verify one rendered prefix.
	// Later outputs without usable measurements remain part of the estimated delta.
	for i := len(bundle.Messages) - 1; i >= 0; i-- {
		candidate := &bundle.Messages[i]
		if candidate.Role != modelprotocol.RoleAssistant || candidate.StopReason == modelenvelope.StopReasonError {
			continue
		}
		candidateUsage := modelenvelope.NormalizeUsage(candidate.Usage)
		if !candidateUsage.InputTokens.Reported || candidateUsage.InputTokens.Count <= 0 ||
			candidate.InputEventSequence <= 0 || candidate.InputEventSequence >= candidate.Sequence ||
			candidate.InputFingerprint == "" ||
			bundle.AgentConfigID == uuid.Nil || candidate.AgentConfigID != bundle.AgentConfigID ||
			bundle.ConfiguredModelRevisionID == uuid.Nil ||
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
		source, usage = candidate, candidateUsage
		break
	}
	if source == nil {
		return
	}
	// Body-limit pruning changes earlier content, so the current and
	// historical renderings no longer necessarily share a prefix.
	if prepared.MediaPruned {
		return
	}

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
			// A result arriving after the measured input changes an earlier turn.
			return
		}
	}
	input.Context = prefix
	previous, err := client.Project(ctx, input)
	if err != nil || previous.InputFingerprint != source.InputFingerprint {
		return
	}
	// Compare complete inputs rendered under the same policy. This includes
	// loaded tool definitions once and follows adapter merging and replay choices.
	// The signed difference also handles removal of synthetic request framing.
	currentTokens, previousTokens := prepared.InputTokenEstimate, previous.InputTokenEstimate
	if currentTokens < 0 || previousTokens < 0 {
		return
	}
	delta := currentTokens - previousTokens
	if (delta > 0 && usage.InputTokens.Count > math.MaxInt-delta) ||
		(delta < 0 && usage.InputTokens.Count <= -delta) {
		return
	}
	prepared.InputTokenEstimate = usage.InputTokens.Count + delta
	prepared.UsesProviderInputUsage = true
}

// RequestInputFingerprint binds a measurement to the actual request. Normalize
// key order and escaping without converting numbers through float64. Only
// top-level output limits are excluded. Keep the identity fields the adapter
// actually sends because they can change which reasoning items survive.
func RequestInputFingerprint(body json.RawMessage, endpoint string) string {
	canonical, err := jsontext.AppendFormat(make([]byte, 0, len(body)), body,
		jsontext.ReorderRawObjects(true), jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
	if err != nil || len(canonical) == 0 || canonical[0] != '{' {
		return ""
	}
	d := jsontext.NewDecoder(bytes.NewBuffer(canonical))
	if _, err := d.ReadToken(); err != nil {
		return ""
	}
	digest := sha256.New()
	// Earlier fingerprints omitted identity even when the request included it.
	digest.Write([]byte("model-input-v2\x00"))
	digest.Write([]byte(endpoint))
	digest.Write([]byte{0, '{'})
	first := true
	for d.PeekKind() != '}' {
		start := d.InputOffset()
		key, err := d.ReadToken()
		if err != nil {
			return ""
		}
		name := key.String()
		if err := d.SkipValue(); err != nil {
			return ""
		}
		switch name {
		case "max_tokens", "max_output_tokens", "max_completion_tokens":
			continue
		}
		if !first {
			digest.Write([]byte{','})
		}
		first = false
		field := canonical[start:d.InputOffset()]
		digest.Write(bytes.TrimPrefix(field, []byte{','}))
	}
	digest.Write([]byte{'}'})
	return hex.EncodeToString(digest.Sum(nil))
}
