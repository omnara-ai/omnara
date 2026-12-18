package model

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOutputBudgetSeparatesAdmissionFromWireAllowance(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		window, allowance, input, minimum int
		reserveFull                       bool
		wantAllowance, wantUsable         int
		wantOver                          bool
	}{
		{
			name:          "large ceiling small input",
			window:        200000,
			allowance:     128000,
			input:         1000,
			wantAllowance: 128000,
			wantUsable:    159040,
		},
		{
			name:          "large ceiling long input",
			window:        200000,
			allowance:     128000,
			input:         120000,
			wantAllowance: 71808,
			wantUsable:    120000,
		},
		{name: "unknown capacity", window: 200000, input: 1000, wantUsable: 159040},
		{name: "unknown still reserves headroom", window: 200000, input: 180000, wantUsable: 159040, wantOver: true},
		{
			name:          "explicit small allowance",
			window:        200000,
			allowance:     8192,
			input:         1000,
			wantAllowance: 8192,
			wantUsable:    183616,
		},
		{name: "small window", window: 1000, allowance: 900, input: 400, wantAllowance: 550, wantUsable: 400},
		{
			name:          "small window needs compaction",
			window:        1000,
			allowance:     900,
			input:         500,
			wantAllowance: 900,
			wantUsable:    450,
			wantOver:      true,
		},
		{
			name:          "thinking minimum exceeds headroom",
			window:        100000,
			allowance:     64000,
			input:         40000,
			minimum:       48001,
			wantAllowance: 55000,
			wantUsable:    40000,
		},
		{
			name:          "thinking needs compaction",
			window:        100000,
			allowance:     64000,
			input:         50000,
			minimum:       48001,
			wantAllowance: 64000,
			wantUsable:    46999,
			wantOver:      true,
		},
		{
			name: "below normal target", window: 200000, allowance: 128000, input: 159039,
			wantAllowance: 32769, wantUsable: 159039,
		},
		{
			name: "at normal target", window: 200000, allowance: 128000, input: 159040,
			wantAllowance: 32768, wantUsable: 159040,
		},
		{
			name: "above normal target", window: 200000, allowance: 128000, input: 159041,
			wantAllowance: 128000, wantUsable: 159040, wantOver: true,
		},
		{
			name: "below thinking target", window: 100000, allowance: 64000, input: 46998, minimum: 48001,
			wantAllowance: 48002, wantUsable: 46998,
		},
		{
			name: "at thinking target", window: 100000, allowance: 64000, input: 46999, minimum: 48001,
			wantAllowance: 48001, wantUsable: 46999,
		},
		{
			name: "above thinking target", window: 100000, allowance: 64000, input: 47000, minimum: 48001,
			wantAllowance: 64000, wantUsable: 46999, wantOver: true,
		},
		{
			name:          "compaction reserves whole allowance",
			window:        100000,
			allowance:     64000,
			reserveFull:   true,
			input:         40000,
			wantAllowance: 64000,
			wantUsable:    31000,
			wantOver:      true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &budgetPrepareClient{
				outputLimitPrepareClient: outputLimitPrepareClient{
					prepareForSendClient: prepareForSendClient{
						capabilities: Capabilities{ContextWindowTokens: tc.window},
					},
					limits: OutputTokenLimits{Minimum: tc.minimum},
				}, estimate: tc.input,
			}
			prepared, err := PrepareForSend(context.Background(), client, PrepareForSendInput{
				Policy: RequestPolicy{
					MaxOutputTokens: tc.allowance,
				}, ReserveFullOutputAllowance: tc.reserveFull, ErrorSource: "budget-test",
			})
			require.NoError(t, err)
			var wire RequestPolicy
			require.NoError(t, json.Unmarshal(prepared.Body, &wire))
			require.Equal(t, tc.wantAllowance, wire.MaxOutputTokens, "wire = %s, prepared = %+v", prepared.Body, prepared)
			require.Equal(t, tc.wantAllowance, prepared.MaxOutputTokens, "wire = %s, prepared = %+v", prepared.Body, prepared)
			require.Equal(t, tc.wantUsable, prepared.InputBudget.UsableInputTokens, "wire = %s, prepared = %+v", prepared.Body,
				prepared)
			require.Equal(t, tc.wantOver, prepared.InputBudget.OverBudget(), "wire = %s, prepared = %+v", prepared.Body,
				prepared)
			if tc.wantAllowance == 0 && string(prepared.Body) != "{}" {
				t.Fatalf("unknown allowance was serialized: %s", prepared.Body)
			}
		})
	}
}

type budgetPrepareClient struct {
	outputLimitPrepareClient
	estimate int
}

func (c *budgetPrepareClient) Prepare(_ context.Context, input PrepareInput) (PreparedRequest, error) {
	body, err := json.Marshal(input.Policy)
	return PreparedRequest{Body: body, InputTokenEstimate: c.estimate}, err
}

func (c *budgetPrepareClient) Project(ctx context.Context, input PrepareInput) (PreparedRequest, error) {
	return c.Prepare(ctx, input)
}
