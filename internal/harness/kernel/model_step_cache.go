package kernel

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// contextEventPageLimit matches the page size modelcontext uses to read a
// transcript window.
const contextEventPageLimit = 500

// modelStepScope holds the reads shared by everything one model step does
// with its claimed context: the model request build, compaction planning and
// its budget probes, and the compaction run. It is created per step and
// discarded when the step returns.
type modelStepScope struct {
	builder   modelcontext.Builder
	store     *modelStepStore
	contextID uuid.UUID
	// snapshot is the agent config captured at the claimed context's
	// watermark, when the step captured it that way.
	snapshot *executionstore.AgentConfigSnapshotRecord
	// policy is the request policy for the claimed context and resolved
	// client, once the step has computed it.
	policy *model.RequestPolicy
}

func newModelStepScope(
	builder modelcontext.Builder,
	contextRow executionstore.ModelCallContextRecord,
) *modelStepScope {
	scope := &modelStepScope{builder: builder, contextID: contextRow.ID}
	if builder.Store != nil {
		scope.store = newModelStepStore(
			builder.Store,
			contextRow.ProjectID,
			contextRow.AgentID,
			contextRow.InputEventSequence,
		)
		scope.builder.Store = scope.store
	}
	if builder.Skills != nil {
		scope.builder.Skills = newModelStepSkillStore(builder.Skills, contextRow.ProjectID)
	}
	return scope
}

// modelStepStore caches modelcontext reads for one model step. Reads bounded
// by the step's event watermark are immutable once that watermark exists, so
// they are cached only for the step's project, agent, and watermark; every
// other call passes through. Integration, MCP, and artifact reads are cached
// for the duration of the step.
type modelStepStore struct {
	modelcontext.Store
	projectID uuid.UUID
	agentID   uuid.UUID
	watermark int64

	mu              sync.Mutex
	checkpoint      *cachedCheckpoint
	events          []executionstore.ContextEventRecord
	eventsAfter     int64
	eventsLoaded    bool
	toolCalls       []executionstore.ToolCallRecord
	toolCallsAfter  int64
	toolCallsLoaded bool
	outputLimits    map[int64]bool
	integrations    map[string]map[uuid.UUID]agentconfig.IntegrationResolution
	conversations   map[uuid.UUID]cachedConversation
	mcpConnections  []executionstore.MCPConnectionRecord
	mcpLoaded       bool
	artifacts       map[uuid.UUID]*artifactstore.ArtifactRecord
	blobs           map[artifactBlobKey]cachedArtifactBlob
}

type cachedCheckpoint struct {
	record executionstore.ContextCheckpointRecord
	found  bool
}

type cachedConversation struct {
	address integrationstore.ConversationAddress
	found   bool
}

type artifactBlobKey struct {
	agentID    uuid.UUID
	artifactID uuid.UUID
}

type cachedArtifactBlob struct {
	content []byte
	record  artifactstore.ArtifactRecord
}

func newModelStepStore(
	inner modelcontext.Store,
	projectID, agentID uuid.UUID,
	watermark int64,
) *modelStepStore {
	return &modelStepStore{
		Store:         inner,
		projectID:     projectID,
		agentID:       agentID,
		watermark:     watermark,
		outputLimits:  map[int64]bool{},
		integrations:  map[string]map[uuid.UUID]agentconfig.IntegrationResolution{},
		conversations: map[uuid.UUID]cachedConversation{},
		artifacts:     map[uuid.UUID]*artifactstore.ArtifactRecord{},
		blobs:         map[artifactBlobKey]cachedArtifactBlob{},
	}
}

func (s *modelStepStore) scoped(projectID, agentID uuid.UUID) bool {
	return projectID == s.projectID && agentID == s.agentID
}

func (s *modelStepStore) GetLatestApplicableContextCheckpoint(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	maxEventSequence int64,
) (executionstore.ContextCheckpointRecord, bool, error) {
	if !s.scoped(projectID, agentID) || maxEventSequence != s.watermark {
		return s.Store.GetLatestApplicableContextCheckpoint(ctx, projectID, agentID, maxEventSequence)
	}
	s.mu.Lock()
	cached := s.checkpoint
	s.mu.Unlock()
	if cached == nil {
		record, found, err := s.Store.GetLatestApplicableContextCheckpoint(ctx, projectID, agentID, maxEventSequence)
		if err != nil {
			return executionstore.ContextCheckpointRecord{}, false, err
		}
		cached = &cachedCheckpoint{record: record, found: found}
		s.mu.Lock()
		s.checkpoint = cached
		s.mu.Unlock()
	}
	return cached.record, cached.found, nil
}

// ListContextEvents loads every context event in (after, watermark] on the
// first in-scope call and answers later calls whose cursor is at or after that
// first cursor from memory, with the same ordering and page limit as the
// store.
func (s *modelStepStore) ListContextEvents(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	afterSequence int64,
	watermark int64,
	limit int32,
) ([]executionstore.ContextEventRecord, error) {
	if !s.scoped(projectID, agentID) || watermark != s.watermark || afterSequence > watermark {
		return s.Store.ListContextEvents(ctx, projectID, agentID, afterSequence, watermark, limit)
	}
	s.mu.Lock()
	loaded, loadedAfter, events := s.eventsLoaded, s.eventsAfter, s.events
	s.mu.Unlock()
	if loaded && afterSequence < loadedAfter {
		return s.Store.ListContextEvents(ctx, projectID, agentID, afterSequence, watermark, limit)
	}
	if !loaded {
		var err error
		events, err = s.loadContextEvents(ctx, afterSequence)
		if err != nil {
			return nil, err
		}
	}
	if limit <= 0 || limit > contextEventPageLimit {
		limit = 100
	}
	start := sort.Search(len(events), func(index int) bool { return events[index].Sequence > afterSequence })
	end := min(start+int(limit), len(events))
	page := make([]executionstore.ContextEventRecord, end-start)
	copy(page, events[start:end])
	return page, nil
}

func (s *modelStepStore) loadContextEvents(
	ctx context.Context, afterSequence int64,
) ([]executionstore.ContextEventRecord, error) {
	var events []executionstore.ContextEventRecord
	cursor := afterSequence
	for {
		page, err := s.Store.ListContextEvents(
			ctx, s.projectID, s.agentID, cursor, s.watermark, contextEventPageLimit,
		)
		if err != nil {
			return nil, err
		}
		events = append(events, page...)
		if len(page) < contextEventPageLimit {
			break
		}
		cursor = page[len(page)-1].Sequence
		if cursor >= s.watermark {
			break
		}
	}
	s.mu.Lock()
	s.events, s.eventsAfter, s.eventsLoaded = events, afterSequence, true
	s.mu.Unlock()
	return events, nil
}

// ListCompletedToolCallsAtWatermark loads the completed tool calls after the
// first in-scope cursor and filters them in memory for later cursors, matching
// the query's predicate (source and result event both after the cursor) and
// ordering.
func (s *modelStepStore) ListCompletedToolCallsAtWatermark(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	afterSequence int64,
	watermark int64,
) ([]executionstore.ToolCallRecord, error) {
	if !s.scoped(projectID, agentID) || watermark != s.watermark || afterSequence < 0 ||
		afterSequence >= watermark {
		return s.Store.ListCompletedToolCallsAtWatermark(ctx, projectID, agentID, afterSequence, watermark)
	}
	s.mu.Lock()
	loaded, loadedAfter, calls := s.toolCallsLoaded, s.toolCallsAfter, s.toolCalls
	s.mu.Unlock()
	if loaded && afterSequence < loadedAfter {
		return s.Store.ListCompletedToolCallsAtWatermark(ctx, projectID, agentID, afterSequence, watermark)
	}
	if !loaded {
		var err error
		calls, err = s.Store.ListCompletedToolCallsAtWatermark(ctx, projectID, agentID, afterSequence, watermark)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.toolCalls, s.toolCallsAfter, s.toolCallsLoaded = calls, afterSequence, true
		s.mu.Unlock()
	}
	out := make([]executionstore.ToolCallRecord, 0, len(calls))
	for _, call := range calls {
		if call.SourceEventSequence > afterSequence && call.ToolResultEventSequence > afterSequence {
			out = append(out, call)
		}
	}
	return out, nil
}

// IsOutputLimitBoundary answers from the cached context events when they cover
// sequence: the event must be a model output that stopped at max_tokens and
// proposed no tool calls. Every model output event is a context event, and a
// model output's tool calls are exactly its tool_call content blocks.
func (s *modelStepStore) IsOutputLimitBoundary(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	sequence int64,
) (bool, error) {
	if !s.scoped(projectID, agentID) || sequence <= 0 || sequence > s.watermark {
		return s.Store.IsOutputLimitBoundary(ctx, projectID, agentID, sequence)
	}
	s.mu.Lock()
	if boundary, ok := s.outputLimits[sequence]; ok {
		s.mu.Unlock()
		return boundary, nil
	}
	eventsLoaded, eventsAfter, events := s.eventsLoaded, s.eventsAfter, s.events
	s.mu.Unlock()
	if eventsLoaded && sequence > eventsAfter {
		if boundary, ok := outputLimitBoundaryFromEvents(events, sequence); ok {
			s.mu.Lock()
			s.outputLimits[sequence] = boundary
			s.mu.Unlock()
			return boundary, nil
		}
	}
	boundary, err := s.Store.IsOutputLimitBoundary(ctx, projectID, agentID, sequence)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	s.outputLimits[sequence] = boundary
	s.mu.Unlock()
	return boundary, nil
}

// outputLimitBoundaryFromEvents reports whether the event at sequence ends
// with an output limit. ok is false when the cached content cannot be decoded.
func outputLimitBoundaryFromEvents(
	events []executionstore.ContextEventRecord,
	sequence int64,
) (boundary bool, ok bool) {
	index, found := sort.Find(len(events), func(index int) int {
		switch {
		case sequence < events[index].Sequence:
			return -1
		case sequence > events[index].Sequence:
			return 1
		}
		return 0
	})
	if !found {
		return false, true
	}
	event := events[index]
	if event.Role != modelprotocol.RoleAssistant || event.StopReason != modelenvelope.StopReasonMaxTokens {
		return false, true
	}
	var parts []struct {
		Type string `json:"type"`
	}
	if len(event.ContentParts) > 0 {
		if err := json.Unmarshal(event.ContentParts, &parts); err != nil {
			return false, false
		}
	}
	for _, part := range parts {
		if part.Type == "tool_call" {
			return false, true
		}
	}
	return true, true
}

func (s *modelStepStore) ListAgentMCPConnections(
	ctx context.Context,
	projectID, agentID uuid.UUID,
) ([]executionstore.MCPConnectionRecord, error) {
	if !s.scoped(projectID, agentID) {
		return s.Store.ListAgentMCPConnections(ctx, projectID, agentID)
	}
	if !s.mcpLoaded {
		connections, err := s.Store.ListAgentMCPConnections(ctx, projectID, agentID)
		if err != nil {
			return nil, err
		}
		s.mcpConnections, s.mcpLoaded = connections, true
	}
	return slices.Clone(s.mcpConnections), nil
}

// seedMCPConnections records the step's current MCP connections. The caller
// must pass the store's current record for every MCP server in the step's
// runtime contract; model context only reads connections for those servers.
func (s *modelStepStore) seedMCPConnections(connections []executionstore.MCPConnectionRecord) {
	s.mcpConnections, s.mcpLoaded = slices.Clone(connections), true
}

func (s *modelStepStore) ResolveIntegrationDefinitions(
	ctx context.Context,
	projectID uuid.UUID,
	ids []uuid.UUID,
) (map[uuid.UUID]agentconfig.IntegrationResolution, error) {
	if projectID != s.projectID {
		return s.Store.ResolveIntegrationDefinitions(ctx, projectID, ids)
	}
	key := idsKey(ids)
	resolved, ok := s.integrations[key]
	if !ok {
		var err error
		resolved, err = s.Store.ResolveIntegrationDefinitions(ctx, projectID, ids)
		if err != nil {
			return nil, err
		}
		s.integrations[key] = resolved
	}
	return maps.Clone(resolved), nil
}

func (s *modelStepStore) GetAgentIntegrationConversation(
	ctx context.Context,
	projectID, agentID, integrationID uuid.UUID,
) (integrationstore.ConversationAddress, bool, error) {
	if !s.scoped(projectID, agentID) {
		return s.Store.GetAgentIntegrationConversation(ctx, projectID, agentID, integrationID)
	}
	conversation, ok := s.conversations[integrationID]
	if !ok {
		address, found, err := s.Store.GetAgentIntegrationConversation(ctx, projectID, agentID, integrationID)
		if err != nil {
			return integrationstore.ConversationAddress{}, false, err
		}
		conversation = cachedConversation{address: address, found: found}
		s.conversations[integrationID] = conversation
	}
	return conversation.address, conversation.found, nil
}

func (s *modelStepStore) ListAgentArtifactsByIDs(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	ids []uuid.UUID,
) ([]artifactstore.ArtifactRecord, error) {
	if !s.scoped(projectID, agentID) {
		return s.Store.ListAgentArtifactsByIDs(ctx, projectID, agentID, ids)
	}
	var missing []uuid.UUID
	seenMissing := make(map[uuid.UUID]struct{})
	for _, id := range ids {
		if _, cached := s.artifacts[id]; cached {
			continue
		}
		if _, queued := seenMissing[id]; queued {
			continue
		}
		seenMissing[id] = struct{}{}
		missing = append(missing, id)
	}
	if len(missing) > 0 {
		fetched, err := s.Store.ListAgentArtifactsByIDs(ctx, projectID, agentID, missing)
		if err != nil {
			return nil, err
		}
		for _, id := range missing {
			s.artifacts[id] = nil
		}
		for _, record := range fetched {
			rec := record
			s.artifacts[record.ID] = &rec
		}
	}
	out := make([]artifactstore.ArtifactRecord, 0, len(ids))
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if record := s.artifacts[id]; record != nil {
			out = append(out, *record)
		}
	}
	return out, nil
}

// GetArtifactBlob caches artifact content for the step. Model context treats
// the returned bytes as read-only.
func (s *modelStepStore) GetArtifactBlob(
	ctx context.Context,
	projectID, agentID, id uuid.UUID,
) ([]byte, artifactstore.ArtifactRecord, error) {
	if projectID != s.projectID {
		return s.Store.GetArtifactBlob(ctx, projectID, agentID, id)
	}
	key := artifactBlobKey{agentID: agentID, artifactID: id}
	blob, ok := s.blobs[key]
	if !ok {
		content, record, err := s.Store.GetArtifactBlob(ctx, projectID, agentID, id)
		if err != nil {
			return nil, artifactstore.ArtifactRecord{}, err
		}
		blob = cachedArtifactBlob{content: content, record: record}
		s.blobs[key] = blob
	}
	return blob.content, blob.record, nil
}

func idsKey(ids []uuid.UUID) string {
	var key strings.Builder
	for _, id := range ids {
		key.WriteString(id.String())
		key.WriteByte(',')
	}
	return key.String()
}

type skillBatchStore interface {
	ListSkillsForDispatch(
		ctx context.Context,
		projectID uuid.UUID,
		ids []uuid.UUID,
	) ([]skillstore.SkillRecord, error)
}

// modelStepSkillStore caches skill dispatch lookups, including not-found
// results, for one model step.
type modelStepSkillStore struct {
	inner     modelcontext.SkillStore
	projectID uuid.UUID
	skills    map[uuid.UUID]cachedSkill
}

type cachedSkill struct {
	record skillstore.SkillRecord
	err    error
}

// modelStepBatchSkillStore also caches batch dispatch lookups when the
// wrapped store supports them.
type modelStepBatchSkillStore struct {
	*modelStepSkillStore
	batch   skillBatchStore
	batches map[string][]skillstore.SkillRecord
}

func newModelStepSkillStore(inner modelcontext.SkillStore, projectID uuid.UUID) modelcontext.SkillStore {
	store := &modelStepSkillStore{inner: inner, projectID: projectID, skills: map[uuid.UUID]cachedSkill{}}
	if batch, ok := inner.(skillBatchStore); ok {
		return &modelStepBatchSkillStore{
			modelStepSkillStore: store,
			batch:               batch,
			batches:             map[string][]skillstore.SkillRecord{},
		}
	}
	return store
}

func (s *modelStepSkillStore) GetSkillForDispatch(
	ctx context.Context,
	projectID uuid.UUID,
	skillID uuid.UUID,
) (skillstore.SkillRecord, error) {
	if projectID != s.projectID {
		return s.inner.GetSkillForDispatch(ctx, projectID, skillID)
	}
	if skill, ok := s.skills[skillID]; ok {
		return skill.record, skill.err
	}
	record, err := s.inner.GetSkillForDispatch(ctx, projectID, skillID)
	if err == nil || storeerr.IsNotFound(err) {
		s.skills[skillID] = cachedSkill{record: record, err: err}
	}
	return record, err
}

func (s *modelStepBatchSkillStore) ListSkillsForDispatch(
	ctx context.Context,
	projectID uuid.UUID,
	ids []uuid.UUID,
) ([]skillstore.SkillRecord, error) {
	if projectID != s.projectID {
		return s.batch.ListSkillsForDispatch(ctx, projectID, ids)
	}
	key := idsKey(ids)
	records, ok := s.batches[key]
	if !ok {
		var err error
		records, err = s.batch.ListSkillsForDispatch(ctx, projectID, ids)
		if err != nil {
			return nil, err
		}
		s.batches[key] = records
	}
	return slices.Clone(records), nil
}

// mcpConnectionEnsureIsReadOnly reports whether mcp.Manager.EnsureConnection
// returns conn as-is, without reading or writing storage, for trigger.
func mcpConnectionEnsureIsReadOnly(
	conn executionstore.MCPConnectionRecord,
	trigger mcp.ConnectionTrigger,
) bool {
	switch conn.State {
	case executionstore.MCPConnectionStateFailed:
		return trigger == mcp.TriggerTurnResume || trigger == mcp.TriggerTurnContinue
	case executionstore.MCPConnectionStateReady:
		return trigger == mcp.TriggerTurnContinue || (trigger == mcp.TriggerTurnResume && conn.UsesCatalog())
	case executionstore.MCPConnectionStateInitializing, executionstore.MCPConnectionStateExpired:
		return false
	}
	return false
}
