package toolpermission

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/stretchr/testify/require"
)

func TestAlwaysAskResolutionUsesInteractionFormAnswer(t *testing.T) {
	request := interactionTestRequest(t)
	for _, test := range []struct {
		name         string
		response     interactionform.Resolution
		wantDecision Decision
		wantReason   string
		wantErr      bool
	}{
		{
			name: "allow",
			response: interactionform.Resolution{Answers: []interactionform.Answer{{
				OptionIndices: []int{AllowOptionIndex},
			}}},
			wantDecision: DecisionAllow,
		},
		{
			name: "deny with reason",
			response: interactionform.Resolution{Answers: []interactionform.Answer{{
				OptionIndices: []int{DenyOptionIndex},
				Text:          "not allowed",
			}}},
			wantDecision: DecisionDeny,
			wantReason:   "not allowed",
		},
		{
			name:     "unknown option",
			response: interactionform.Resolution{Answers: []interactionform.Answer{{OptionIndices: []int{2}}}},
			wantErr:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolution, err := Resolve(request, test.response)
			require.Equal(t, test.wantErr, err != nil, "Resolve() error = %v", err)
			require.Equal(t, test.wantDecision, resolution.Decision, "Resolve() = %+v", resolution)
			require.Equal(t, test.wantReason, resolution.Reason, "Resolve() = %+v", resolution)
		})
	}
}

func TestParseRequestNormalizesAuthorizationInput(t *testing.T) {
	request := interactionTestRequest(t)
	request.Authorization.Input = json.RawMessage(`{"value":9007199254740993,"a":2}`)
	raw, err := json.Marshal(request)
	require.NoError(t, err, "marshal request")
	parsed, err := ParseRequest(raw)
	require.NoError(t, err, "parse request")
	if got, want := string(parsed.Authorization.Input), `{"a":2,"value":9007199254740993}`; got != want {
		t.Fatalf("authorization input = %s, want %s", got, want)
	}
}

func interactionTestRequest(t *testing.T) Request {
	t.Helper()
	authorization, err := NewAuthorization("test_tool", json.RawMessage(`{}`))
	require.NoError(t, err, "authorization")
	mode, ok := FindMode(CommonModeDescriptors(), ModeAlwaysAsk)
	require.True(t, ok, "always_ask mode missing")
	value, err := NewAllowDenyForm("Permission requested", nil)
	require.NoError(t, err, "interaction form")
	request, err := NewRequest(mode, DefaultSelection(ModeAlwaysAsk), authorization, value)
	require.NoError(t, err, "request")
	return request
}
