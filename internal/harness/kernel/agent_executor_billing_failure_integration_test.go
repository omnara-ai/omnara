//go:build integration

package kernel

import (
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestCreditRefusalRetriesWithAffordableOutputTokens(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                string
		affordable          int
		streamedRefusal     bool
		billed              bool
		outputBeforeRefusal bool
		retryFails          bool
		canceledBeforeRetry bool
		wantMaxOutputTokens []int
		wantSucceeded       int
		wantErrorEvents     int
		wantTextEvents      int
	}{
		{
			name:                "retries at minimum",
			affordable:          model.MinimumAffordableOutputTokens,
			wantMaxOutputTokens: []int{128_000, model.MinimumAffordableOutputTokens},
			wantSucceeded:       1,
		},
		{
			name:                "below minimum",
			affordable:          model.MinimumAffordableOutputTokens - 1,
			wantMaxOutputTokens: []int{128_000},
		},
		{
			name:                "streamed refusal retries without an error event",
			affordable:          model.MinimumAffordableOutputTokens,
			streamedRefusal:     true,
			wantMaxOutputTokens: []int{128_000, model.MinimumAffordableOutputTokens},
			wantSucceeded:       1,
			wantTextEvents:      1,
		},
		{
			name:                "streamed refusal publishes a failed retry's error",
			affordable:          model.MinimumAffordableOutputTokens,
			streamedRefusal:     true,
			retryFails:          true,
			wantMaxOutputTokens: []int{128_000, model.MinimumAffordableOutputTokens},
			wantErrorEvents:     1,
		},
		{
			name:                "streamed refusal below minimum keeps its error event",
			affordable:          model.MinimumAffordableOutputTokens - 1,
			streamedRefusal:     true,
			wantMaxOutputTokens: []int{128_000},
			wantErrorEvents:     1,
		},
		{
			name:                "refusal the provider billed is not resent",
			affordable:          model.MinimumAffordableOutputTokens,
			billed:              true,
			wantMaxOutputTokens: []int{128_000},
		},
		{
			name:                "refusal after streamed output is not resent",
			affordable:          model.MinimumAffordableOutputTokens,
			outputBeforeRefusal: true,
			wantMaxOutputTokens: []int{128_000},
			wantErrorEvents:     1,
			wantTextEvents:      1,
		},
		{
			name:                "canceled call is not retried",
			affordable:          model.MinimumAffordableOutputTokens,
			canceledBeforeRetry: true,
			wantMaxOutputTokens: []int{128_000},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newKernelFixture(t, ctx)
			agentID, userID := f.createAgent(t, ctx, "openai/affordable", f.Now)
			input := f.admitContentInputTurn(t, ctx, agentID, userID, "start", f.Now.Add(time.Millisecond))
			client := &sequenceKernelModel{
				providerModelSlug:           "affordable",
				capabilities:                model.Capabilities{ContextWindowTokens: 1_000_000, MaxOutputTokens: new(128_000)},
				bodyIncludesMaxOutputTokens: true,
				mayReportAffordableOutput:   true,
				errs: []error{model.ProviderError{
					Kind: model.ErrorKindBillingAccount, Source: "fixture", Message: "requires more credits",
					AffordableOutputTokens: new(test.affordable),
				}},
				responses: []model.Response{{
					ID:         "resp-affordable",
					Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "done"}},
					StopReason: model.StopReasonEndTurn,
				}},
			}
			if test.billed {
				client.errorResponses = []model.Response{{ProviderReportedCostUSD: "0.02"}}
			}
			streamError := model.StreamEvent{Kind: model.StreamEventError, Error: &model.StreamError{Message: "failed"}}
			if test.streamedRefusal {
				client.streamEvents = []model.StreamEvent{streamError}
			}
			if test.outputBeforeRefusal {
				client.streamEvents = []model.StreamEvent{
					{Kind: model.StreamEventBlockStart, Block: &model.StreamBlock{Kind: model.StreamBlockText}},
					{Kind: model.StreamEventTextDelta, Delta: "partial"},
					streamError,
				}
			}
			if test.retryFails {
				client.errs = append(client.errs, model.ProviderError{
					Kind: model.ErrorKindTransient, Source: "fixture", Message: "stream reset",
				})
			}
			prepares := 0
			client.afterPrepare = func() {
				prepares++
				switch {
				case prepares == 1 && test.canceledBeforeRetry:
					_, err := f.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
						ProjectID: kernelTestProjectID, AgentID: agentID, Actor: kernelTestOmnaraActorParams(t, userID),
					})
					require.NoError(t, err)
				case prepares == 2 && test.streamedRefusal && test.retryFails:
					client.streamEvents = []model.StreamEvent{streamError}
				case prepares == 2 && test.streamedRefusal:
					client.streamEvents = []model.StreamEvent{
						{Kind: model.StreamEventBlockStart, Block: &model.StreamBlock{Kind: model.StreamBlockText}},
						{Kind: model.StreamEventTextDelta, Delta: "done"},
					}
				}
			}
			publisher := &capturingStreamPublisher{}
			executor := AgentExecutor{
				Store: f.Store, ModelResolver: liveTestModelResolver(f.Store, client), StreamPublisher: publisher,
			}
			err := executor.ExecuteModelWork(ctx, input)
			if !test.canceledBeforeRetry {
				require.NoError(t, err)
			}
			errorEvents, textEvents := 0, 0
			for _, envelope := range publisher.envelopes(t) {
				if envelope.Event.Kind == model.StreamEventError {
					errorEvents++
				}
				if envelope.Event.Kind == model.StreamEventTextDelta {
					textEvents++
				}
			}
			require.Equal(t, test.wantErrorEvents, errorEvents)
			require.Equal(t, test.wantTextEvents, textEvents)
			var maxOutputTokens []int
			for _, responded := range client.responded {
				maxOutputTokens = append(maxOutputTokens, responded.Policy.MaxOutputTokens)
			}
			require.Equal(t, test.wantMaxOutputTokens, maxOutputTokens)
			if len(client.responded) == 2 {
				require.NotEmpty(t, client.responded[0].Bundle.Messages)
				require.Equal(t, client.responded[0].Bundle, client.responded[1].Bundle)
			}
			var succeeded, total int
			require.NoError(t, f.Pool.QueryRow(ctx, `
				SELECT count(*) FILTER (WHERE state = 'succeeded'), count(*)
				FROM model_call_contexts WHERE agent_id = $1`, agentID).Scan(&succeeded, &total))
			require.Equal(t, test.wantSucceeded, succeeded)
			require.Equal(t, 1, total)
		})
	}
}

func TestBillingFailureSaysWhoseCreditsRanOut(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		managed   bool
		admission bool
		want      string
	}{
		{name: "omnara", managed: true, admission: true, want: storeerr.InsufficientOmnaraCreditsMessage},
		{
			name:    "operator-key",
			managed: true,
			want:    `Model provider "operator-key-prod" returned a billing error: requires more credits`,
		},
		{name: "own-key", want: `Model provider "own-key-prod" returned a billing error: requires more credits`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newKernelFixture(t, ctx)
			if test.managed {
				f.provisionClusterModel(t, ctx, test.name+"-prod", "billing-model")
			}
			if test.admission {
				f.setManagedWorkAdmission(t, ctx, true)
			}
			agentID, userID := f.createAgent(t, ctx, test.name+"/billing-model", f.Now)
			input := f.admitContentInputTurn(t, ctx, agentID, userID, "start", f.Now.Add(time.Millisecond))
			client := &sequenceKernelModel{
				providerModelSlug: "billing-model",
				errs: []error{model.ProviderError{
					Kind: model.ErrorKindBillingAccount, Source: "fixture", Message: "requires more credits",
				}},
			}
			executor := AgentExecutor{Store: f.Store, ModelResolver: liveTestModelResolver(f.Store, client)}
			require.NoError(t, executor.ExecuteModelWork(ctx, input))
			var shown, recorded string
			require.NoError(t, f.Pool.QueryRow(ctx, `
				SELECT block.text_content, context.error_message
				FROM model_outputs output
				JOIN content_blocks block ON block.agent_id = output.agent_id AND block.owner_model_output_id = output.id
				JOIN model_call_contexts context
				  ON context.agent_id = output.agent_id AND context.id = output.model_call_context_id
				WHERE output.agent_id = $1 AND block.block_kind = 'error'`, agentID).Scan(&shown, &recorded))
			require.Equal(t, test.want, shown)
			require.Equal(t, "requires more credits", recorded)
		})
	}
}
