package modelcontext

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

type BuildInput struct {
	ProjectID                  uuid.UUID
	AgentID                    uuid.UUID
	TurnID                     uuid.UUID
	OpeningInputIDs            []uuid.UUID
	Now                        time.Time
	AgentConfigSnapshot        *executionstore.AgentConfigSnapshotRecord
	RuntimeContract            *agentconfig.RuntimeContract
	CheckpointOverride         *CheckpointRef
	MediaProjector             MediaProjector
	TextAttachmentBudgetTokens int
}

type Bundle struct {
	ProjectID                 uuid.UUID                `json:"-"`
	AgentID                   uuid.UUID                `json:"-"`
	TurnID                    uuid.UUID                `json:"-"`
	OpeningInputIDs           []uuid.UUID              `json:"-"`
	InputEventSequence        int64                    `json:"-"`
	AgentConfigID             uuid.UUID                `json:"-"`
	ConfiguredModelRevisionID uuid.UUID                `json:"-"`
	SafetyIdentifier          string                   `json:"-"`
	SystemPrompt              string                   `json:"system_prompt"`
	Messages                  []Message                `json:"messages"`
	ToolSpecs                 []ToolSpec               `json:"tool_specs"`
	ToolResults               []ToolResultRef          `json:"tool_results"`
	ContextCheckpoint         *CheckpointRef           `json:"context_checkpoint,omitempty"`
	ResolvedMedia             map[string]ResolvedMedia `json:"resolved_media,omitempty"`
	ImagePreviews             *ImagePreviews           `json:"-"`
	RenderedMedia             []RenderedMedia          `json:"-"`
	OutputNoProgressRetries   int                      `json:"output_no_progress_retries,omitempty"`
}

type MediaProjector interface {
	ProjectRenderedMedia(Bundle) []RenderedMedia
}

type mediaOccurrenceOwner uint8

const (
	mediaOccurrenceOwnerUnknown mediaOccurrenceOwner = iota
	mediaOccurrenceOwnerMessage
	mediaOccurrenceOwnerToolResult
)

type MediaOccurrenceRef struct {
	ownerKind  mediaOccurrenceOwner
	ownerIndex int
	partIndex  int
}

type ResolvedMediaOccurrence struct {
	Ref         MediaOccurrenceRef
	Media       ResolvedMedia
	MessageRole modelprotocol.MessageRole
	Opening     bool
}

func (o ResolvedMediaOccurrence) IsToolResult() bool {
	return o.Ref.ownerKind == mediaOccurrenceOwnerToolResult
}

type RenderedMedia struct {
	OmissionReason     string
	Opening            bool
	Occurrence         MediaOccurrenceRef
	Media              ResolvedMedia
	Representation     string
	RouteParsed        bool
	TokenEstimate      int
	MultiModelEstimate bool
}

const (
	MediaRepresentationInline     = "inline"
	MediaRepresentationInlineText = "inline_text"
)

const (
	InputModalityText  = "text"
	InputModalityImage = "image"
	InputModalityFile  = "file"
	InputModalityAudio = "audio"
)

func (m RenderedMedia) InputModality() string {
	switch m.Media.Kind {
	case AttachmentKindImage:
		return InputModalityImage
	case AttachmentKindDocument:
		if m.RouteParsed || m.Representation == MediaRepresentationInlineText {
			return ""
		}
		return InputModalityFile
	case AttachmentKindAudio:
		return InputModalityAudio
	}
	return ""
}

type Message struct {
	InputFingerprint          string                               `json:"-"`
	InputEventSequence        int64                                `json:"-"`
	AgentConfigID             uuid.UUID                            `json:"-"`
	ConfiguredModelRevisionID uuid.UUID                            `json:"-"`
	Usage                     modelenvelope.Usage                  `json:"-"`
	ID                        string                               `json:"-"`
	AgentInputID              string                               `json:"-"`
	ModelCallContextID        string                               `json:"-"`
	Role                      modelprotocol.MessageRole            `json:"role"`
	Sequence                  int64                                `json:"sequence,omitempty"`
	Content                   json.RawMessage                      `json:"content"`
	ProviderReplay            json.RawMessage                      `json:"-"`
	ProviderReplaySource      modelenvelope.ProviderReplayIdentity `json:"-"`
	StopReason                modelenvelope.StopReason             `json:"-"`
	OutputNoProgressRetries   int                                  `json:"-"`
}

type ToolSpec struct {
	Name           string                   `json:"name"`
	Description    string                   `json:"description"`
	InputSchema    json.RawMessage          `json:"input_schema"`
	OutputSchema   json.RawMessage          `json:"-"`
	Deferred       bool                     `json:"deferred,omitempty"`
	Type           string                   `json:"-"`
	Permission     toolpermission.Selection `json:"-"`
	CodeMode       bool                     `json:"-"`
	TimeoutSeconds *int                     `json:"-"`
}

type ToolResultRef struct {
	ToolCallID          string                           `json:"-"`
	DurableID           string                           `json:"-"`
	EventID             string                           `json:"-"`
	SourceEventSequence int64                            `json:"-"`
	ResultEventSequence int64                            `json:"-"`
	ModelCallContextID  string                           `json:"-"`
	ProviderCallID      string                           `json:"-"`
	Name                string                           `json:"name"`
	Type                string                           `json:"-"`
	Input               json.RawMessage                  `json:"input"`
	Outcome             executionstore.ToolResultOutcome `json:"-"`
	ContentParts        json.RawMessage                  `json:"content_parts"`
}

type CheckpointRef struct {
	ID                             string `json:"-"`
	Sequence                       int64  `json:"-"`
	SummarizedThroughEventSequence int64  `json:"summarized_through_event_sequence"`
	Summary                        string `json:"summary"`
	EndsWithOutputLimit            bool   `json:"-"`
}
