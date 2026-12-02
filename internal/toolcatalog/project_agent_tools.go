package toolcatalog

import (
	"encoding/json"
	"github.com/omnara-ai/omnara/internal/tooloutput"
)

const MaxAgentToolTargets = 100
const MaxAgentListPageSize = 100

func projectAgentTools() ([]Entry, error) {
	selector := func(prefix, control, title string) map[string]any {
		return map[string]any{
			"type": "array", "maxItems": MaxAgentToolTargets, "uniqueItems": true,
			"title": title, "x-omnara-control": control,
			"items": map[string]any{"type": "string", "pattern": "^" + prefix + "_[a-z2-7]{25}[aeimquy4]$",
				"not": map[string]any{"const": prefix + "_aaaaaaaaaaaaaaaaaaaaaaaaaa"}},
		}
	}
	schema := objectSchema(map[string]any{
		"agent_ids":         selector("agt", "agents", "Allowed top-level agents"),
		"agent_profile_ids": selector("aprf", "agent_profiles", "Allowed agent profiles"),
	}, nil)
	var alternatives []map[string]any
	for _, key := range []string{"agent_ids", "agent_profile_ids"} {
		alternatives = append(alternatives, map[string]any{"required": []string{key},
			"properties": map[string]any{key: map[string]any{"minItems": 1}}})
	}
	schema["anyOf"] = alternatives
	configSchema, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	list, err := toolEntry(ToolNameListProjectAgents,
		"List permitted top-level agents in this project. Pass next_cursor as cursor to continue. "+
			"Reading and messaging use the separate permissions of read_agent_events and message_agent.", nil, map[string]any{
			"cursor": map[string]any{"type": "string", "maxLength": 1024},
			"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": MaxAgentListPageSize},
		}, tooloutput.ListProjectAgentsSchema)
	if err != nil {
		return nil, err
	}
	message, err := toolEntry(ToolNameMessageAgent,
		"Queue a message for a permitted top-level agent in your project. Returns immediately with an input_id; "+
			"delivery does not mean the message has been read. The agent processes it after its current work, "+
			"including any pending question or approval. Your identity is included in the message. "+
			"Replies are not forwarded automatically; use read_agent_events to inspect progress if permitted.",
		[]string{"agent_id", "message"}, map[string]any{
			"agent_id": map[string]any{"type": "string", "pattern": `^agt_[a-z2-7]{26}$`,
				"description": "The recipient's agent_id, as returned by list_project_agents."},
			"message": map[string]any{"type": "string", "minLength": 1, "maxLength": 20000,
				"description": "Message text to send to the agent."},
		}, tooloutput.MessageAgentSchema)
	if err != nil {
		return nil, err
	}
	read, err := agentTimelineTool(ToolNameReadAgentEvents,
		"Read a permitted top-level agent's timeline in your project. Without turn_id, returns recent turns; "+
			"with turn_id, returns that turn's events. Page older turns with before_turn_sequence, or older events "+
			"with before_sequence. Use this to read messages, responses, and tool results.",
		"The agent_id (agt_...) of an agent configured for this tool.", tooloutput.ReadAgentEventsSchema)
	if err != nil {
		return nil, err
	}
	entries := []Entry{list, message, read}
	for i := range entries {
		entries[i].ConfigSchema = configSchema
	}
	return entries, nil
}
