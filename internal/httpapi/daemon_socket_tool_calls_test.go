package httpapi

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/stretchr/testify/require"
)

func TestDaemonSocketToolCallCancelDetachesServedCall(t *testing.T) {
	const id = "prc\x00k-1"
	offer := daemonprotocol.ToolCallOffer{ProcessID: "prc", OfferID: "o-a"}
	offer.Key = "k-1"
	socket := newDaemonSocket(nil, nil, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil, false)
	call := newServedToolCall(offer)
	socket.toolCalls[id] = call
	require.NoError(t, socket.handleToolCallCancel(t.Context(), daemonprotocol.Message{
		ToolCallCancel: &daemonprotocol.ToolCallCancel{ProcessID: "prc", Key: "k-1", OfferID: "o-a"}}))
	select {
	case <-call.detached:
	default:
		t.Fatal("the cancel must detach the served call")
	}
	require.NotContains(t, socket.toolCalls, id)
}

func TestDaemonSocketToolCallCancelDropsQueuedReplacement(t *testing.T) {
	const id = "prc\x00k-1"
	first := daemonprotocol.ToolCallOffer{ProcessID: "prc", OfferID: "o-a"}
	first.Key = "k-1"
	second := first
	second.OfferID = "o-b"
	socket := newDaemonSocket(nil, nil, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil, false)
	call := newServedToolCall(first)
	socket.toolCalls[id] = call
	require.NoError(t, socket.handleToolCallOffer(t.Context(), daemonprotocol.Message{ToolCallOffer: &second}))
	require.NotNil(t, call.next)
	require.NoError(t, socket.handleToolCallCancel(t.Context(), daemonprotocol.Message{
		ToolCallCancel: &daemonprotocol.ToolCallCancel{ProcessID: "prc", Key: "k-1", OfferID: "o-b"}}))
	require.Nil(t, call.next, "the queued replacement is dropped")
	require.Same(t, call, socket.toolCalls[id], "the original call is still served")
}

func TestDaemonSocketToolCallDetachLeavesReplacementForFreshServe(t *testing.T) {
	const id = "prc\x00k-1"
	first := daemonprotocol.ToolCallOffer{ProcessID: "prc", OfferID: "o-a"}
	first.Key = "k-1"
	second := first
	second.OfferID = "o-b"
	socket := newDaemonSocket(nil, nil, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil, false)
	call := newServedToolCall(first)
	socket.toolCalls[id] = call
	require.NoError(t, socket.handleToolCallOffer(t.Context(), daemonprotocol.Message{ToolCallOffer: &second}))
	require.NoError(t, socket.handleToolCallCancel(t.Context(), daemonprotocol.Message{
		ToolCallCancel: &daemonprotocol.ToolCallCancel{ProcessID: "prc", Key: "k-1", OfferID: "o-a"}}))
	select {
	case <-call.detached:
	default:
		t.Fatal("the first waiter is detached")
	}
	require.NotContains(t, socket.toolCalls, id)
	require.NotNil(t, call.next, "the replacement is left for the serve that follows")
	require.Equal(t, "o-b", call.next.OfferID)
}

func TestDaemonSocketToolCallDetachDuringAdoption(t *testing.T) {
	const id = "prc\x00k-1"
	first := daemonprotocol.ToolCallOffer{ProcessID: "prc", OfferID: "o-a"}
	first.Key = "k-1"
	second := first
	second.OfferID = "o-b"
	detach := func(t *testing.T, socket *daemonSocket, offerID string) {
		t.Helper()
		require.NoError(t, socket.handleToolCallCancel(t.Context(), daemonprotocol.Message{
			ToolCallCancel: &daemonprotocol.ToolCallCancel{ProcessID: "prc", Key: "k-1", OfferID: offerID}}))
	}
	detached := func(call *servedToolCall) bool {
		select {
		case <-call.detached:
			return true
		default:
			return false
		}
	}
	for _, tc := range []struct {
		name     string
		leaves   []string
		adopted  bool
		detached bool
		offerID  string
	}{
		{name: "previous waiter leaves", leaves: []string{"o-a"}, adopted: true, offerID: "o-b"},
		{name: "replacement leaves", leaves: []string{"o-b"}, adopted: true, detached: true},
		{name: "both leave", leaves: []string{"o-a", "o-b"}, adopted: true, detached: true},
		{name: "previous waiter leaves a refused replacement", leaves: []string{"o-a"}, detached: true},
		{name: "refused replacement leaves", leaves: []string{"o-b"}, offerID: "o-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := newDaemonSocket(nil, nil, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil, false)
			call := newServedToolCall(first)
			socket.toolCalls[id] = call
			require.NoError(t, socket.handleToolCallOffer(t.Context(), daemonprotocol.Message{ToolCallOffer: &second}))
			next := socket.nextToolCallOffer(id, call)
			require.NotNil(t, next)
			for _, offerID := range tc.leaves {
				detach(t, socket, offerID)
			}
			require.False(t, detached(call), "the call stays served until the replacement is settled")
			require.Same(t, call, socket.toolCalls[id])

			socket.adoptToolCallOffer(id, call, next, tc.adopted)
			require.Equal(t, tc.detached, detached(call))
			if tc.detached {
				require.NotContains(t, socket.toolCalls, id)
				return
			}
			require.Same(t, call, socket.toolCalls[id], "the remaining waiter is still served")
			require.Equal(t, tc.offerID, call.offerID)
			detach(t, socket, tc.offerID)
			require.True(t, detached(call), "a later detach from the remaining waiter still applies")
		})
	}
}

func TestJSONHasNUL(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"a":"b"}`:              false,
		`{"a":"\\u0000"}`:        false,
		`{"a":"x\u0000"}`:        true,
		`{"a":[{"b":"\u0000"}]}`: true,
		`{"k\u0000":1}`:          true,
	} {
		require.Equal(t, want, jsonHasNUL(json.RawMessage(raw)), raw)
	}
}
