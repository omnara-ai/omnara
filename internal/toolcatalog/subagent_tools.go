package toolcatalog

import "github.com/omnara-ai/omnara/internal/tooloutput"

const (
	spawnAgentToolDescription = "Launch a subagent for a complex, multi-step task or for independent work you want " +
		"to run in parallel. Pick `agent` from the configured subagent keys listed below: `self` keys copy your own " +
		"configuration and `profile` keys use another agent profile. The subagent starts with a clean context, so " +
		"`task` must be complete and self-contained. Returns immediately with the subagent's id. It runs in the " +
		"background and its final answer arrives later as a message from it. Never " +
		"guess or predict a pending subagent's result. Its answer is not shown to the user, so relay what matters. " +
		"`name` is a display label only; address the subagent by the `agent_id` in the result."
	readAgentToolDescription = "Read an allowed agent's timeline by agent_id. " +
		"Without turn_id, returns recent turns with opening_events, latest_event, and latest_semantic_event, showing each event once. " +
		"Page older turns with before_turn_sequence. With turn_id, returns its latest events oldest first; page older events with before_sequence. " +
		"Results are limited to 50 KiB per page. Read a truncated turn with turn_id. A truncated event contains a content preview."
	sendAgentMessageToolDescription = "Send a message to an allowed agent. It reads the message after its current model call and tool batch finish. " +
		"Sending cancels any open question or permission request and resumes an idle recipient."
	stopAgentToolDescription = "Stop a subagent by agent_id. Cancels its current work and leaves it idle with its context intact. " +
		"Pass `archive: true` to also archive it " +
		"and its own subagents, after which it can no longer be messaged. Use it to interrupt a subagent that " +
		"is taking too long or to end one you no longer need."
	listAgentsToolDescription = "List active agents you can discover and their relation to you. " +
		"Use relation to filter results. Continue with your own next_cursor as cursor and the same relation. " +
		"Reading and messaging have their own permissions."
	agentReferenceDescription    = "The recipient or timeline owner’s agent_id (agt_...)."
	subagentReferenceDescription = "The subagent's agent_id (agt_...) as returned by spawn_agent or list_agents."
)

func spawnAgentTool() (Entry, error) {
	return toolEntry(
		ToolNameSpawnAgent,
		spawnAgentToolDescription,
		[]string{"agent", "task"},
		map[string]any{
			"agent": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": "Subagent key from the configured subagents.",
			},
			"task": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": "Complete, self-contained instructions for the subagent. It has no other context.",
			},
			"name": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   64,
				"description": "Optional display label shown in the console and in messages from the subagent.",
			},
		},
		tooloutput.SpawnAgentSchema,
	)
}

func readAgentTool() (Entry, error) {
	return toolEntry(
		ToolNameReadAgent, readAgentToolDescription,
		[]string{"agent_id"},
		map[string]any{
			"agent_id": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": agentReferenceDescription,
			},
			"turn_id": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": "A turn id (trn_...) from a previous timeline result. When set, returns that turn's events instead of the turn list.",
			},
			"before_turn_sequence": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"description": "Without turn_id: return turns before this turn sequence, newest first. Omit or pass 0 for the latest turns. Use next_before_turn_sequence from the previous result to page.",
			},
			"before_sequence": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"description": "With turn_id: return events before this sequence. Omit or pass 0 for the latest page. Use next_before_sequence from the previous result to page older events.",
			},
			"limit": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"maximum":     500,
				"description": "Maximum turns (default 10, at most 100) or events (default 20, at most 500) to return.",
			},
		},
		tooloutput.ReadAgentSchema,
	)
}

func sendAgentMessageTool() (Entry, error) {
	return toolEntry(
		ToolNameSendAgentMessage,
		sendAgentMessageToolDescription,
		[]string{"agent_id", "message"},
		map[string]any{
			"agent_id": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": agentReferenceDescription,
			},
			"message": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": "Message text delivered to the agent.",
			},
		},
		tooloutput.SendAgentMessageSchema,
	)
}

func stopAgentTool() (Entry, error) {
	return toolEntry(
		ToolNameStopAgent,
		stopAgentToolDescription,
		[]string{"agent_id"},
		map[string]any{
			"agent_id": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": subagentReferenceDescription,
			},
			"archive": map[string]any{
				"type":        "boolean",
				"description": "Also archive the subagent and its subagents instead of leaving it idle. Defaults to false.",
			},
		},
		tooloutput.StopAgentSchema,
	)
}

func listAgentsTool() (Entry, error) {
	return toolEntry(ToolNameListAgents, listAgentsToolDescription, nil, map[string]any{
		"relation": map[string]any{"type": "string", "enum": []string{"all", "subagent", "peer"}, "default": "all"},
		"cursor":   map[string]any{"type": "string", "maxLength": 1024},
		"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": MaxAgentListPageSize},
	}, tooloutput.ListAgentsSchema)
}

const MaxAgentListPageSize = 100
