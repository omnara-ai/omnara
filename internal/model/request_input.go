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
	// Body-limit pruning can change earlier turns even if their own projection still matches.
	if prepared.MediaPrunedForBodyLimit ||
		bundle.AgentConfigID == uuid.Nil || bundle.ConfiguredModelRevisionID == uuid.Nil {
		return
	}
	var source *modelcontext.Message
	var measuredTokens int
	// Verify only the newest compatible prefix. Later unmeasured turns count toward the delta.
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
		source, measuredTokens = candidate, candidateUsage.InputTokens.Count
		break
	}
	if source == nil {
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
	// Removing synthetic framing can make the rendered delta negative.
	currentTokens, previousTokens := prepared.InputTokenEstimate, previous.InputTokenEstimate
	if currentTokens < 0 || previousTokens < 0 {
		return
	}
	delta := currentTokens - previousTokens
	if (delta > 0 && measuredTokens > math.MaxInt-delta) ||
		(delta < 0 && measuredTokens <= -delta) {
		return
	}
	// Keep the local estimate as a floor when a fallback can price the same image differently.
	for _, media := range previous.RenderedMedia {
		if media.MultiModelEstimate && measuredTokens < previousTokens {
			return
		}
	}
	prepared.InputTokenEstimate = measuredTokens + delta
	prepared.UsesProviderInputUsage = true
}

// RequestInputFingerprint normalizes key order and escaping without rounding JSON numbers.
// Exclude only output limits. Identity fields can affect which reasoning the provider retains.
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
