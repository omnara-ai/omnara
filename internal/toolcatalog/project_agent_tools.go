package toolcatalog

import "encoding/json"

const MaxAgentToolTargets = 100

func projectAgentTools() ([]Entry, error) {
	configSchema, err := json.Marshal(objectSchema(map[string]any{
		"agent_ids": map[string]any{
			"type": "array", "minItems": 1, "maxItems": MaxAgentToolTargets, "uniqueItems": true,
			"title": "Allowed agents", "description": "Agents in this project that this tool can access.",
			"x-omnara-control": "agents",
			"items": map[string]any{
				"type": "string", "pattern": `^agt_[a-z2-7]{25}[aeimquy4]$`,
				"not": map[string]any{"const": "agt_aaaaaaaaaaaaaaaaaaaaaaaaaa"},
			},
		},
	}, []string{"agent_ids"}))
	if err != nil {
		return nil, err
	}
	list, err := toolEntry(ToolNameListProjectAgents,
		"List the agents configured for this tool in your project, with their agent_id, name, state, and last activity. "+
			"Reading and messaging use the separate permissions of read_agent_events and message_agent.", nil, nil)
	if err != nil {
		return nil, err
	}
	message, err := toolEntry(ToolNameMessageAgent,
		"Queue a message for a configured agent in your project. Returns immediately with an input_id; "+
			"delivery does not mean the message has been read. The agent processes it after its current work, "+
			"including any pending question or approval. Your identity is included in the message. "+
			"Replies are not forwarded automatically; use read_agent_events to inspect progress if permitted.",
		[]string{"agent_id", "message"}, map[string]any{
			"agent_id": map[string]any{"type": "string", "pattern": `^agt_[a-z2-7]{26}$`,
				"description": "The recipient's agent_id, as returned by list_project_agents."},
			"message": map[string]any{"type": "string", "minLength": 1, "maxLength": 20000,
				"description": "Message text to send to the agent."},
		})
	if err != nil {
		return nil, err
	}
	read, err := agentTimelineTool(ToolNameReadAgentEvents,
		"Read a configured agent's timeline in your project. Without turn_id, returns recent turns; "+
			"with turn_id, returns that turn's events. Page older turns with before_turn_sequence, or older events "+
			"with before_sequence. Use this to read messages, responses, and tool results.",
		"The agent_id (agt_...) of an agent configured for this tool.")
	if err != nil {
		return nil, err
	}
	entries := []Entry{list, message, read}
	for i := range entries {
		entries[i].ConfigSchema = configSchema
	}
	return entries, nil
}
