package events

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

var (
	testEventID = uuid.MustParse("018f0000-0000-7000-8000-000000000001")
	testAgentID = uuid.MustParse("018f0000-0000-7000-8000-000000000002")
)

func TestNewCreatesValidEvent(t *testing.T) {
	at := time.Date(2026, 4, 27, 12, 0, 0, 0, time.UTC)

	event, err := New(NewInput{
		ID:             testEventID,
		AgentID:        testAgentID,
		Sequence:       1,
		Kind:           KindAgentInput,
		At:             at,
		IdempotencyKey: "idem_1",
	})
	require.NoError(t, err, "new event")

	require.Equal(t, testEventID, event.ID, "unexpected ids: %+v", event)
	require.Equal(t, testAgentID, event.AgentID, "unexpected ids: %+v", event)
	require.Equal(t, int64(1), event.Sequence, "unexpected sequence")
	require.Equal(t, KindAgentInput, event.Kind, "unexpected kind")
	require.True(t, event.At.Equal(at), "unexpected time: %s", event.At)
}

func TestNewRequiresTimestamp(t *testing.T) {
	_, err := New(NewInput{ID: testEventID, AgentID: testAgentID, Sequence: 1, Kind: KindAgentInput})
	require.Error(t, err, "expected error")
}

func TestNewRejectsInvalidEvents(t *testing.T) {
	at := time.Date(2026, 4, 27, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		input NewInput
	}{
		{name: "missing id", input: NewInput{AgentID: testAgentID, Sequence: 1, Kind: KindAgentInput, At: at}},
		{name: "missing agent", input: NewInput{ID: testEventID, Sequence: 1, Kind: KindAgentInput, At: at}},
		{
			name:  "bad sequence",
			input: NewInput{ID: testEventID, AgentID: testAgentID, Sequence: 0, Kind: KindAgentInput, At: at},
		},
		{
			name:  "unknown kind",
			input: NewInput{ID: testEventID, AgentID: testAgentID, Sequence: 1, Kind: "unknown", At: at},
		},
		{
			name:  "non-frontier kind",
			input: NewInput{ID: testEventID, AgentID: testAgentID, Sequence: 1, Kind: Kind("process"), At: at},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.input)
			require.Error(t, err, "expected error")
		})
	}
}
