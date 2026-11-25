package httpapi

import (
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
