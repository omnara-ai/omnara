package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/stretchr/testify/require"
)

// fakeStepStore answers modelcontext reads like executionstore.Store does and
// counts every call.
type fakeStepStore struct {
	events     []executionstore.ContextEventRecord
	toolCalls  []executionstore.ToolCallRecord
	boundaries map[int64]bool
	calls      map[string]int
}

func (s *fakeStepStore) count(name string) { s.calls[name]++ }

func (s *fakeStepStore) IsOutputLimitBoundary(_ context.Context, _, _ uuid.UUID, sequence int64) (bool, error) {
	s.count("IsOutputLimitBoundary")
	return s.boundaries[sequence], nil
}

func (s *fakeStepStore) CaptureAgentConfigForModelContext(
	context.Context, uuid.UUID, uuid.UUID,
) (executionstore.AgentConfigSnapshotRecord, error) {
	s.count("CaptureAgentConfigForModelContext")
	return executionstore.AgentConfigSnapshotRecord{}, nil
}

func (s *fakeStepStore) ListContextEvents(
	_ context.Context,
	_, _ uuid.UUID,
	afterSequence, watermark int64,
	limit int32,
) ([]executionstore.ContextEventRecord, error) {
	s.count("ListContextEvents")
	if watermark < afterSequence {
		return nil, errors.New("watermark must be at or after sequence cursor")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	out := []executionstore.ContextEventRecord{}
	for _, event := range s.events {
		if event.Sequence > afterSequence && event.Sequence <= watermark && len(out) < int(limit) {
			out = append(out, event)
		}
	}
	return out, nil
}

func (s *fakeStepStore) ListCompletedToolCallsAtWatermark(
	_ context.Context,
	_, _ uuid.UUID,
	afterSequence, watermark int64,
) ([]executionstore.ToolCallRecord, error) {
	s.count("ListCompletedToolCallsAtWatermark")
	if afterSequence < 0 || watermark < afterSequence {
		return nil, errors.New("watermark must be at or after the non-negative event cursor")
	}
	out := []executionstore.ToolCallRecord{}
	for _, call := range s.toolCalls {
		if call.SourceEventSequence > afterSequence && call.SourceEventSequence <= watermark &&
			call.ToolResultEventSequence > afterSequence && call.ToolResultEventSequence <= watermark {
			out = append(out, call)
		}
	}
	return out, nil
}

func (s *fakeStepStore) GetLatestApplicableContextCheckpoint(
	_ context.Context,
	_, _ uuid.UUID,
	maxEventSequence int64,
) (executionstore.ContextCheckpointRecord, bool, error) {
	s.count("GetLatestApplicableContextCheckpoint")
	return executionstore.ContextCheckpointRecord{CheckpointEventSequence: maxEventSequence}, true, nil
}

func (s *fakeStepStore) ListAgentMCPConnections(
	context.Context, uuid.UUID, uuid.UUID,
) ([]executionstore.MCPConnectionRecord, error) {
	s.count("ListAgentMCPConnections")
	return []executionstore.MCPConnectionRecord{{ServerKey: "docs"}}, nil
}

func (s *fakeStepStore) ListAgentArtifactsByIDs(
	_ context.Context,
	_, _ uuid.UUID,
	ids []uuid.UUID,
) ([]artifactstore.ArtifactRecord, error) {
	s.count("ListAgentArtifactsByIDs")
	out := make([]artifactstore.ArtifactRecord, 0, len(ids))
	for _, id := range ids {
		out = append(out, artifactstore.ArtifactRecord{ID: id})
	}
	return out, nil
}

func (s *fakeStepStore) GetArtifactBlob(
	_ context.Context,
	_, _, id uuid.UUID,
) ([]byte, artifactstore.ArtifactRecord, error) {
	s.count("GetArtifactBlob")
	return []byte(id.String()), artifactstore.ArtifactRecord{ID: id}, nil
}

func (s *fakeStepStore) GetAgentIntegrationConversation(
	context.Context, uuid.UUID, uuid.UUID, uuid.UUID,
) (integrationstore.ConversationAddress, bool, error) {
	s.count("GetAgentIntegrationConversation")
	return integrationstore.ConversationAddress{Kind: "channel", Ref: "C1"}, true, nil
}

func (s *fakeStepStore) ResolveIntegrationDefinitions(
	_ context.Context,
	_ uuid.UUID,
	ids []uuid.UUID,
) (map[uuid.UUID]agentconfig.IntegrationResolution, error) {
	s.count("ResolveIntegrationDefinitions")
	out := map[uuid.UUID]agentconfig.IntegrationResolution{}
	for _, id := range ids {
		out[id] = agentconfig.IntegrationResolution{}
	}
	return out, nil
}

func contextEvent(
	sequence int64,
	role modelprotocol.MessageRole,
	stop modelenvelope.StopReason,
	parts string,
) executionstore.ContextEventRecord {
	return executionstore.ContextEventRecord{
		Sequence: sequence, Role: role, StopReason: stop, ContentParts: json.RawMessage(parts),
	}
}

var (
	stepProjectID = uuid.MustParse("00000000-0000-0000-0000-00000000c001")
	stepAgentID   = uuid.MustParse("00000000-0000-0000-0000-00000000c002")
)

func TestModelStepStoreSlicesContextEventsInMemory(t *testing.T) {
	const watermark = 1300
	inner := &fakeStepStore{calls: map[string]int{}}
	for sequence := int64(1); sequence <= watermark+5; sequence++ {
		if sequence%7 == 0 {
			continue // events filtered out of model context leave gaps
		}
		inner.events = append(inner.events, contextEvent(sequence, modelprotocol.RoleUser, "", `[]`))
	}
	store := newModelStepStore(inner, stepProjectID, stepAgentID, watermark)
	ctx := context.Background()

	first, err := store.ListContextEvents(ctx, stepProjectID, stepAgentID, 10, watermark, 500)
	require.NoError(t, err)
	require.Equal(t, 3, inner.calls["ListContextEvents"], "the first in-scope call loads every page")
	for _, probe := range []struct {
		after int64
		limit int32
	}{{10, 500}, {11, 500}, {600, 500}, {1250, 500}, {watermark, 500}, {40, 0}, {40, 501}, {40, 3}} {
		got, err := store.ListContextEvents(ctx, stepProjectID, stepAgentID, probe.after, watermark, probe.limit)
		require.NoError(t, err)
		want, err := inner.ListContextEvents(ctx, stepProjectID, stepAgentID, probe.after, watermark, probe.limit)
		require.NoError(t, err)
		require.Equal(t, want, got, "after=%d limit=%d", probe.after, probe.limit)
	}
	require.Len(t, first, 500, "first page")
	require.Equal(t, int64(11), first[0].Sequence, "first page")
	callsBefore := inner.calls["ListContextEvents"]
	for range 3 {
		_, err = store.ListContextEvents(ctx, stepProjectID, stepAgentID, 500, watermark, 500)
		require.NoError(t, err)
	}
	require.Equal(t, callsBefore, inner.calls["ListContextEvents"], "later cursors are served from memory")

	got, err := store.ListContextEvents(ctx, stepProjectID, stepAgentID, 5, watermark, 500)
	require.NoError(t, err)
	require.Equal(t, int64(6), got[0].Sequence, "cursor before the cached base")
	require.Equal(t, callsBefore+1, inner.calls["ListContextEvents"], "a cursor before the cached base passes through")
	_, err = store.ListContextEvents(ctx, stepProjectID, stepAgentID, 500, watermark+1, 500)
	require.NoError(t, err)
	_, err = store.ListContextEvents(ctx, stepProjectID, uuid.New(), 500, watermark, 500)
	require.NoError(t, err)
	_, err = store.ListContextEvents(ctx, stepProjectID, stepAgentID, watermark+1, watermark, 500)
	require.Error(t, err, "an invalid cursor still reaches the store")
	require.Equal(t, callsBefore+4, inner.calls["ListContextEvents"], "other watermarks and agents pass through")
}

func TestModelStepStoreFiltersToolCallsInMemory(t *testing.T) {
	const watermark = 40
	inner := &fakeStepStore{calls: map[string]int{}}
	for index, sequences := range [][2]int64{{3, 4}, {3, 9}, {8, 12}, {12, 13}, {20, 41}, {30, 31}, {39, 40}} {
		inner.toolCalls = append(inner.toolCalls, executionstore.ToolCallRecord{
			ID: uuid.New(), Name: string(rune('a' + index)),
			SourceEventSequence: sequences[0], ToolResultEventSequence: sequences[1],
		})
	}
	store := newModelStepStore(inner, stepProjectID, stepAgentID, watermark)
	ctx := context.Background()
	for _, after := range []int64{2, 2, 3, 4, 8, 11, 12, 30, 39} {
		got, err := store.ListCompletedToolCallsAtWatermark(ctx, stepProjectID, stepAgentID, after, watermark)
		require.NoError(t, err)
		want, err := inner.ListCompletedToolCallsAtWatermark(ctx, stepProjectID, stepAgentID, after, watermark)
		require.NoError(t, err)
		require.Equal(t, want, got, "after=%d", after)
	}
	// Each comparison above also called the fake directly once.
	require.Equal(t, 1+9, inner.calls["ListCompletedToolCallsAtWatermark"], "later cursors are served from memory")

	_, err := store.ListCompletedToolCallsAtWatermark(ctx, stepProjectID, stepAgentID, 1, watermark)
	require.NoError(t, err)
	_, err = store.ListCompletedToolCallsAtWatermark(ctx, stepProjectID, stepAgentID, watermark, watermark)
	require.NoError(t, err)
	_, err = store.ListCompletedToolCallsAtWatermark(ctx, stepProjectID, stepAgentID, 5, watermark+1)
	require.NoError(t, err)
	require.Equal(t, 1+9+3, inner.calls["ListCompletedToolCallsAtWatermark"],
		"earlier cursors, empty ranges, and other watermarks pass through")
}

func TestModelStepStoreRulesOutNonMaxTokensOutputLimitBoundaries(t *testing.T) {
	const watermark = 10
	inner := &fakeStepStore{calls: map[string]int{}, boundaries: map[int64]bool{2: true, 4: true, 9: true}}
	inner.events = []executionstore.ContextEventRecord{
		contextEvent(2, modelprotocol.RoleAssistant, modelenvelope.StopReasonMaxTokens, `[{"type":"text","text":"cut"}]`),
		contextEvent(3, modelprotocol.RoleUser, "", `[{"type":"text","text":"hi"}]`),
		contextEvent(4, modelprotocol.RoleAssistant, modelenvelope.StopReasonMaxTokens, `[]`),
		contextEvent(5, modelprotocol.RoleAssistant, modelenvelope.StopReasonMaxTokens,
			`[{"type":"text","text":"x"},{"type":"tool_call","tool_call_id":"00000000-0000-0000-0000-000000000001"}]`),
		contextEvent(6, modelprotocol.RoleAssistant, modelenvelope.StopReasonEndTurn, `[{"type":"text","text":"done"}]`),
		contextEvent(9, modelprotocol.RoleAssistant, modelenvelope.StopReasonMaxTokens, `[]`),
	}
	store := newModelStepStore(inner, stepProjectID, stepAgentID, watermark)
	ctx := context.Background()
	_, err := store.ListContextEvents(ctx, stepProjectID, stepAgentID, 2, watermark, 500)
	require.NoError(t, err)

	for sequence := int64(3); sequence <= watermark; sequence++ {
		got, err := store.IsOutputLimitBoundary(ctx, stepProjectID, stepAgentID, sequence)
		require.NoError(t, err)
		require.Equal(t, inner.boundaries[sequence], got, "sequence %d", sequence)
	}
	// Only max_tokens assistant events (4, 5, 9) hit the store; non-assistant,
	// end_turn, and missing sequences are ruled out from cached events.
	require.Equal(t, 3, inner.calls["IsOutputLimitBoundary"])

	// Repeat checks for max_tokens sequences are memoized.
	for _, seq := range []int64{4, 5, 9} {
		got, err := store.IsOutputLimitBoundary(ctx, stepProjectID, stepAgentID, seq)
		require.NoError(t, err)
		require.Equal(t, inner.boundaries[seq], got)
	}
	require.Equal(t, 3, inner.calls["IsOutputLimitBoundary"])

	got, err := store.IsOutputLimitBoundary(ctx, stepProjectID, stepAgentID, 2)
	require.NoError(t, err)
	require.True(t, got, "the cached base boundary comes from the store")
	_, err = store.IsOutputLimitBoundary(ctx, stepProjectID, stepAgentID, 2)
	require.NoError(t, err)
	require.Equal(t, 4, inner.calls["IsOutputLimitBoundary"], "store answers are reused within the step")
	_, err = store.IsOutputLimitBoundary(ctx, stepProjectID, stepAgentID, watermark+1)
	require.NoError(t, err)
	require.Equal(t, 5, inner.calls["IsOutputLimitBoundary"], "sequences after the watermark pass through")
}

func TestModelStepStoreCachesStepReads(t *testing.T) {
	const watermark = 10
	inner := &fakeStepStore{calls: map[string]int{}}
	store := newModelStepStore(inner, stepProjectID, stepAgentID, watermark)
	ctx := context.Background()
	ids := []uuid.UUID{uuid.New(), uuid.New()}
	for range 3 {
		_, _, err := store.GetLatestApplicableContextCheckpoint(ctx, stepProjectID, stepAgentID, watermark)
		require.NoError(t, err)
		connections, err := store.ListAgentMCPConnections(ctx, stepProjectID, stepAgentID)
		require.NoError(t, err)
		connections[0].ServerKey = "mutated"
		resolved, err := store.ResolveIntegrationDefinitions(ctx, stepProjectID, ids)
		require.NoError(t, err)
		delete(resolved, ids[0])
		_, _, err = store.GetAgentIntegrationConversation(ctx, stepProjectID, stepAgentID, ids[0])
		require.NoError(t, err)
		artifacts, err := store.ListAgentArtifactsByIDs(ctx, stepProjectID, stepAgentID, ids)
		require.NoError(t, err)
		artifacts[0].ID = uuid.Nil
		_, _, err = store.GetArtifactBlob(ctx, stepProjectID, stepAgentID, ids[0])
		require.NoError(t, err)
	}
	for _, name := range []string{
		"GetLatestApplicableContextCheckpoint", "ListAgentMCPConnections", "ResolveIntegrationDefinitions",
		"GetAgentIntegrationConversation", "ListAgentArtifactsByIDs", "GetArtifactBlob",
	} {
		require.Equal(t, 1, inner.calls[name], "%s calls", name)
	}
	connections, err := store.ListAgentMCPConnections(ctx, stepProjectID, stepAgentID)
	require.NoError(t, err)
	require.Equal(t, "docs", connections[0].ServerKey, "callers cannot mutate cached connections")
	resolved, err := store.ResolveIntegrationDefinitions(ctx, stepProjectID, ids)
	require.NoError(t, err)
	require.Len(t, resolved, 2, "callers cannot mutate cached integrations")
	artifacts, err := store.ListAgentArtifactsByIDs(ctx, stepProjectID, stepAgentID, ids)
	require.NoError(t, err)
	require.Equal(t, ids[0], artifacts[0].ID, "callers cannot mutate cached artifacts")

	_, _, err = store.GetLatestApplicableContextCheckpoint(ctx, stepProjectID, stepAgentID, watermark-1)
	require.NoError(t, err)
	_, err = store.ListAgentMCPConnections(ctx, stepProjectID, uuid.New())
	require.NoError(t, err)
	_, err = store.ListAgentArtifactsByIDs(ctx, stepProjectID, stepAgentID, ids[:1])
	require.NoError(t, err)
	require.Equal(t, 1, inner.calls["ListAgentArtifactsByIDs"], "artifact subsets are served from per-id cache")
	_, err = store.ListAgentArtifactsByIDs(ctx, stepProjectID, stepAgentID, []uuid.UUID{ids[0], uuid.New()})
	require.NoError(t, err)
	require.Equal(t, 2, inner.calls["GetLatestApplicableContextCheckpoint"], "other watermarks pass through")
	require.Equal(t, 2, inner.calls["ListAgentMCPConnections"], "other agents pass through")
	require.Equal(t, 2, inner.calls["ListAgentArtifactsByIDs"], "uncached artifact ids are loaded")

	seeded := newModelStepStore(inner, stepProjectID, stepAgentID, watermark)
	seeded.seedMCPConnections([]executionstore.MCPConnectionRecord{{ServerKey: "seeded"}})
	connections, err = seeded.ListAgentMCPConnections(ctx, stepProjectID, stepAgentID)
	require.NoError(t, err)
	require.Equal(t, "seeded", connections[0].ServerKey, "seeded connections")
	require.Equal(t, 2, inner.calls["ListAgentMCPConnections"], "seeded connections are not listed again")
}

type countingSkillCatalogStore struct {
	entries map[uuid.UUID]skillstore.SkillCatalogEntry
	err     error
	calls   int
}

func (s *countingSkillCatalogStore) ListSkillCatalogEntries(
	_ context.Context,
	_ uuid.UUID,
	ids []uuid.UUID,
) ([]skillstore.SkillCatalogEntry, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	var out []skillstore.SkillCatalogEntry
	for _, id := range ids {
		if entry, ok := s.entries[id]; ok {
			out = append(out, entry)
		}
	}
	return out, nil
}

func TestModelStepSkillStoreCachesLookups(t *testing.T) {
	ctx := context.Background()
	found, missing := uuid.New(), uuid.New()
	inner := &countingSkillCatalogStore{
		entries: map[uuid.UUID]skillstore.SkillCatalogEntry{found: {ID: found, Name: "s", Description: "d"}},
	}
	store := newModelStepSkillStore(inner, stepProjectID)
	for range 3 {
		entries, err := store.ListSkillCatalogEntries(ctx, stepProjectID, []uuid.UUID{missing, found})
		require.NoError(t, err)
		require.Equal(t, []skillstore.SkillCatalogEntry{{ID: found, Name: "s", Description: "d"}}, entries)
	}
	require.Equal(t, 1, inner.calls, "batch lookups are cached")
	_, err := store.ListSkillCatalogEntries(ctx, uuid.New(), []uuid.UUID{found})
	require.NoError(t, err)
	require.Equal(t, 2, inner.calls, "other projects pass through")

	failingInner := &countingSkillCatalogStore{err: errors.New("database unavailable")}
	failingStore := newModelStepSkillStore(failingInner, stepProjectID)
	for range 2 {
		_, err := failingStore.ListSkillCatalogEntries(ctx, stepProjectID, []uuid.UUID{found})
		require.EqualError(t, err, "database unavailable")
	}
	require.Equal(t, 2, failingInner.calls, "failures are not cached")
}

func TestModelStepStoreDoesNotNarrowCachedWindowOnLaterLoad(t *testing.T) {
	const watermark = 20
	inner := &fakeStepStore{calls: map[string]int{}}
	for seq := int64(1); seq <= watermark; seq++ {
		inner.events = append(inner.events, contextEvent(seq, modelprotocol.RoleUser, "", `[]`))
	}
	store := newModelStepStore(inner, stepProjectID, stepAgentID, watermark)
	ctx := context.Background()

	// Load the wider window first (after=0), then simulate a narrower load
	// finishing after it: the wider base cursor (0) must be kept.
	_, err := store.loadContextEvents(ctx, 0)
	require.NoError(t, err)
	_, err = store.loadContextEvents(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, int64(0), store.eventsAfter)
	callsBefore := inner.calls["ListContextEvents"]
	got, err := store.ListContextEvents(ctx, stepProjectID, stepAgentID, 5, watermark, 500)
	require.NoError(t, err)
	require.Equal(t, int64(6), got[0].Sequence)
	require.Equal(t, callsBefore, inner.calls["ListContextEvents"], "wider cached window still serves cursor 5")
}
