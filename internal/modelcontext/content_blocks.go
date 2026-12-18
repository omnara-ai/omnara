package modelcontext

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

type BlockType string

const (
	BlockText           BlockType = "text"
	BlockMediaRef       BlockType = "media_ref"
	BlockReasoning      BlockType = "reasoning"
	BlockError          BlockType = "error"
	BlockToolCall       BlockType = "tool_call"
	BlockStructuredData BlockType = "structured_data"
)

// ContentBlock is validated before adapter rendering. The only untyped value
// is a tool's structured result, which can be arbitrary JSON.
type ContentBlock struct {
	Type       BlockType
	Text       string
	ArtifactID string
	Media      *RenderedMedia // Only set for occurrences selected for this projection.
	ToolCallID string
	Value      json.RawMessage
}

// VisibleText is the text used outside provider replay. In particular, a
// reasoning block with no acceptable replay never becomes visible input.
func (b ContentBlock) VisibleText() string {
	switch b.Type {
	case BlockReasoning, BlockToolCall:
		return ""
	case BlockMediaRef:
		return mediaRefText(b.ArtifactID, "")
	case BlockStructuredData:
		return StructuredDataText(b.Value)
	case BlockText, BlockError:
		if strings.TrimSpace(b.Text) != "" {
			return b.Text
		}
	}
	return ""
}

type blockOwner uint8

const (
	userBlocks blockOwner = iota
	assistantBlocks
	resultBlocks
)

// The owner determines which blocks are legal. Each block has exactly one
// value alongside its discriminator. Validate before exposing it to adapters.
func messageBlocks(role modelprotocol.MessageRole, raw json.RawMessage) ([]ContentBlock, error) {
	owner, err := messageOwner(role)
	if err != nil {
		return nil, err
	}
	return decodeBlocks(raw, owner)
}

func messageOwner(role modelprotocol.MessageRole) (blockOwner, error) {
	switch role {
	case modelprotocol.RoleUser:
		return userBlocks, nil
	case modelprotocol.RoleAssistant:
		return assistantBlocks, nil
	default:
		return 0, fmt.Errorf("unsupported message role %q", role)
	}
}

func toolResultBlocks(raw json.RawMessage) ([]ContentBlock, error) {
	return decodeBlocks(raw, resultBlocks)
}

func decodeBlocks(raw json.RawMessage, owner blockOwner) ([]ContentBlock, error) {
	var records []struct {
		Type       BlockType       `json:"type"`
		Text       *string         `json:"text"`
		ArtifactID *string         `json:"artifact_id"`
		ToolCallID *string         `json:"tool_call_id"`
		Value      json.RawMessage `json:"value"`
	}
	if err := jsonv2.Unmarshal(raw, &records, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	if records == nil {
		return nil, errors.New("content must be a JSON array")
	}
	blocks := make([]ContentBlock, len(records))
	for i, r := range records {
		b := ContentBlock{Type: r.Type}
		switch r.Type {
		case BlockText, BlockReasoning, BlockError:
			if r.Type != BlockText && owner != assistantBlocks {
				return nil, fmt.Errorf("%s is only valid on model outputs", r.Type)
			}
			if r.Text == nil {
				return nil, fmt.Errorf("content block %d: text is required", i)
			}
			b.Text = *r.Text
			r.Text = nil
		case BlockMediaRef:
			if r.ArtifactID == nil || *r.ArtifactID == "" {
				return nil, fmt.Errorf("content block %d: artifact_id is required", i)
			}
			b.ArtifactID = *r.ArtifactID
			r.ArtifactID = nil
		case BlockToolCall:
			if owner != assistantBlocks {
				return nil, errors.New("tool_call is only valid on model outputs")
			}
			if r.ToolCallID == nil || *r.ToolCallID == "" {
				return nil, fmt.Errorf("content block %d: tool_call_id is required", i)
			}
			b.ToolCallID = *r.ToolCallID
			r.ToolCallID = nil
		case BlockStructuredData:
			if owner != resultBlocks {
				return nil, fmt.Errorf("content block %d: unsupported type %q", i, r.Type)
			}
			if r.Value == nil {
				return nil, fmt.Errorf("tool result block %d: value is required", i)
			}
			b.Value = r.Value
			r.Value = nil
		default:
			return nil, fmt.Errorf("content block %d: unsupported type %q", i, r.Type)
		}
		if r.Value != nil || r.Text != nil || r.ArtifactID != nil || r.ToolCallID != nil {
			return nil, fmt.Errorf("content block %d has unsupported fields", i)
		}
		blocks[i] = b
	}
	return blocks, nil
}
