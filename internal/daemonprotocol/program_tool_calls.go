package daemonprotocol

import "encoding/json"

const (
	ProgramToolCallStateAwaitingApproval = "awaiting_approval"
	ProgramToolCallStateAwaitingResult   = "awaiting_result"
	ProgramToolCallStateCompleted        = "completed"

	ProgramToolCallOutcomeSucceeded = "succeeded"
	ProgramToolCallOutcomeFailed    = "failed"

	ProgramToolCallContentText           = "text"
	ProgramToolCallContentStructuredData = "structured_data"

	ProgramToolCallMaxInputBytes     = MaxMessageBytes - 16*1024
	ProgramToolCallContentChunkBytes = 512 * 1024
	ProgramToolCallMaxKeyBytes       = 128
	ProgramToolCallMaxNameBytes      = 256
	ProgramToolCallMaxErrorBytes     = 4096
)

func ValidProgramToolCallKey(key string) bool {
	if key == "" || len(key) > ProgramToolCallMaxKeyBytes {
		return false
	}
	for i := range len(key) {
		if key[i] < '!' || key[i] > '~' {
			return false
		}
	}
	return true
}

type ProgramToolCallRequest struct {
	Key   string          `json:"key"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type ProgramToolCallResult struct {
	ToolCallID string                   `json:"tool_call_id,omitempty"`
	State      string                   `json:"state"`
	Outcome    string                   `json:"outcome,omitempty"`
	Content    []ProgramToolCallContent `json:"content,omitempty"`
}

type ProgramToolCallContent struct {
	Type       string          `json:"type"`
	Text       string          `json:"text,omitempty"`
	Value      json.RawMessage `json:"value,omitempty"`
	ArtifactID string          `json:"artifact_id,omitempty"`
}

type ToolCallOffer struct {
	ProcessID string `json:"process_id"`
	OfferID   string `json:"offer_id,omitempty"`
	ProgramToolCallRequest
}

type ToolCallReport struct {
	ProcessID string `json:"process_id"`
	Key       string `json:"key"`
	OfferID   string `json:"offer_id,omitempty"`
	ProgramToolCallResult
	ContentChunk *ToolCallContentChunk `json:"content_chunk,omitempty"`
	AckStatus    AckStatus             `json:"ack_status,omitempty"`
	ErrorCode    string                `json:"error_code,omitempty"`
	Error        string                `json:"error,omitempty"`
}

type ToolCallContentChunk struct {
	Index int    `json:"index"`
	Final bool   `json:"final,omitempty"`
	Data  []byte `json:"data"`
}

type ToolCallCancel struct {
	ProcessID string `json:"process_id"`
	Key       string `json:"key"`
	OfferID   string `json:"offer_id,omitempty"`
}
