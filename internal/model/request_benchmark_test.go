package model_test

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

// Keep input size constant to separate per-message overhead from the extra
// work of verifying the measured prefix. No network or database calls.
func BenchmarkPrepareForSend(b *testing.B) {
	caps := model.Capabilities{ContextWindowTokens: 200_000, DefaultMaxOutputTokens: 4096}
	for _, adapter := range adapterWireClients(wireClientConfig{capabilities: caps}) {
		client := adapter.client
		for _, name := range []string{"Single", "History", "Measured"} {
			b.Run(adapter.name+"/"+name, func(b *testing.B) {
				n, size := 1, 320_000
				if name == "History" || name == "Measured" {
					n = 101
				}
				bundle := modelcontext.Bundle{
					AgentConfigID: uuid.New(), ConfiguredModelRevisionID: uuid.New(), InputEventSequence: int64(n),
				}
				for i := range n {
					msg := modelcontext.Message{
						ID: strconv.Itoa(i), Role: modelprotocol.RoleUser, Sequence: int64(i + 1),
						Content: json.RawMessage(`[{"type":"text","text":"` + strings.Repeat("a", size/n) + `"}]`),
					}
					if i%2 == 1 {
						msg.Role = modelprotocol.RoleAssistant
						msg.StopReason = modelenvelope.StopReasonEndTurn
					}
					bundle.Messages = append(bundle.Messages, msg)
				}
				ctx := b.Context()
				policy := model.RequestPolicyFromCapabilities(caps)
				run := func() model.PreparedRequest {
					p, err := model.PrepareForSend(ctx, client, model.PrepareForSendInput{Context: bundle, Policy: policy})
					if err != nil {
						b.Fatal(err)
					}
					return p
				}
				if name == "Measured" {
					prev := run()
					bundle.InputEventSequence += 2
					bundle.Messages = append(bundle.Messages, modelcontext.Message{
						ID: "reply", Role: modelprotocol.RoleAssistant, Sequence: int64(n + 1),
						Content:       json.RawMessage(`[{"type":"text","text":"answer"}]`),
						AgentConfigID: bundle.AgentConfigID, ConfiguredModelRevisionID: bundle.ConfiguredModelRevisionID,
						InputFingerprint:   prev.InputFingerprint,
						InputEventSequence: int64(n), StopReason: modelenvelope.StopReasonEndTurn,
						ProviderReplaySource: model.ProviderReplayIdentityForClient("", client),
						Usage: modelenvelope.Usage{
							InputTokens: modelenvelope.Reported(80_000), OutputTokens: modelenvelope.Reported(5),
						},
					}, modelcontext.Message{
						ID: "new", Role: modelprotocol.RoleUser, Sequence: int64(n + 2),
						Content: json.RawMessage(`[{"type":"text","text":"continue"}]`),
					})
				}
				p := run()
				if !p.InputBudget.Fits() || p.UsesProviderInputUsage != (name == "Measured") {
					b.Fatalf("unexpected estimate %d or usage %v", p.InputTokenEstimate, p.UsesProviderInputUsage)
				}
				b.ReportAllocs()

				for b.Loop() {
					p = run()
				}
				b.ReportMetric(float64(len(p.Body)), "request-B")
			})
		}
	}
}

// Each shape contributes about 320 KB on the wire. Verify that the benchmark
// did not silently fall back to a short text reference or discard replay.
func BenchmarkPrepareRichContext(b *testing.B) {
	caps := model.Capabilities{ContextWindowTokens: 200_000, DefaultMaxOutputTokens: 4096, SupportsReasoning: true}
	providerID := uuid.New().String()
	for _, adapter := range adapterWireClients(wireClientConfig{capabilities: caps, modelProviderConfigID: providerID}) {
		for _, shape := range []string{"ToolResults", "Image", "Replay"} {
			b.Run(adapter.name+"/"+shape, func(b *testing.B) {
				input := model.PrepareForSendInput{Policy: model.RequestPolicyFromCapabilities(caps)}
				bundle := &input.Context
				bundle.Messages = []modelcontext.Message{{
					Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"inspect"}]`),
				}}
				switch shape {
				case "ToolResults":
					for i := range 20 {
						id, seq := strconv.Itoa(i), int64(2*i+2)
						bundle.Messages = append(bundle.Messages, modelcontext.Message{
							Sequence: seq, Role: modelprotocol.RoleAssistant, ModelCallContextID: id,
							Content:    json.RawMessage(`[{"type":"tool_call","tool_call_id":"` + id + `"}]`),
							StopReason: modelenvelope.StopReasonToolUse,
						})
						bundle.ToolResults = append(bundle.ToolResults, modelcontext.ToolResultRef{
							ToolCallID: id, ProviderCallID: id, ModelCallContextID: id, Name: "read",
							SourceEventSequence: seq, ResultEventSequence: seq + 1, Outcome: "succeeded",
							Input:        json.RawMessage(`{}`),
							ContentParts: json.RawMessage(`[{"type":"text","text":"` + strings.Repeat("a", 16000) + `"}]`),
						})
					}
					bundle.InputEventSequence = 41
				case "Image":
					id := uuid.NewString()
					bundle.Messages[0].Content = json.RawMessage(`[{"type":"media_ref","artifact_id":"` + id + `"}]`)
					bundle.ResolvedMedia = map[string]modelcontext.ResolvedMedia{id: {
						ArtifactID: id, Kind: modelcontext.AttachmentKindImage, MediaType: "image/png",
						Data: make([]byte, 240_000), SizeBytes: 240_000,
					}}
					bundle.InputEventSequence = 1
				case "Replay":
					reply := modelcontext.Message{
						Role: modelprotocol.RoleAssistant, Sequence: 2, StopReason: modelenvelope.StopReasonEndTurn,
						Usage: modelenvelope.Usage{OutputTokens: modelenvelope.Reported(500)},
					}
					setReasoningReplay(&reply, adapter.client, providerID, strings.Repeat("a", 320_000))
					bundle.Messages = append(bundle.Messages, reply)
					bundle.InputEventSequence = 2
				}
				ctx := b.Context()
				run := func() model.PreparedRequest {
					p, err := model.PrepareForSend(ctx, adapter.client, input)
					if err != nil {
						b.Fatal(err)
					}
					return p
				}
				p := run()
				if len(p.Body) < 320_000 || !p.InputBudget.Fits() {
					b.Fatalf("unexpected body size %d or estimate %d", len(p.Body), p.InputTokenEstimate)
				}
				b.ReportAllocs()
				for b.Loop() {
					p = run()
				}
				b.ReportMetric(float64(len(p.Body)), "request-B")
			})
		}
	}
}
