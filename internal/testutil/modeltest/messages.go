package modeltest

import (
	"encoding/json"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func WithToolCallLinks(
	message modelcontext.Message,
	toolCallIDs ...string,
) modelcontext.Message {
	var blocks []json.RawMessage
	if err := json.Unmarshal(message.Content, &blocks); err != nil {
		panic(err)
	}
	for _, toolCallID := range toolCallIDs {
		block, err := json.Marshal(map[string]string{"type": "tool_call", "tool_call_id": toolCallID})
		if err != nil {
			panic(err)
		}
		blocks = append(blocks, block)
	}
	content, err := json.Marshal(blocks)
	if err != nil {
		panic(err)
	}
	message.Content = content
	return message
}

func AssistantToolCallMessage(
	modelCallContextID string,
	toolCallIDs ...string,
) modelcontext.Message {
	return WithToolCallLinks(modelcontext.Message{
		Role:               modelprotocol.RoleAssistant,
		Sequence:           1,
		ModelCallContextID: modelCallContextID,
		Content:            json.RawMessage(`[]`),
	}, toolCallIDs...)
}
