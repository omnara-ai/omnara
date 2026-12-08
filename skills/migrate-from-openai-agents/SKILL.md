---
name: migrate-from-openai-agents
description: Migrate an OpenAI Agents SDK (openai-agents or @openai/agents) or Responses API agent project to Omnara. Use when the user asks to migrate from OpenAI Agents SDK/API to Omnara or run /migrate-from-openai-agents.
---

# Migrate from OpenAI Agents SDK to Omnara

Port an [OpenAI Agents SDK](https://developers.openai.com/api/docs/guides/agents/sdk)
(`openai-agents` Python or `@openai/agents` TypeScript) or Responses API agent
project to Omnara: move agent definitions, durable conversation state, approvals,
MCP servers, skills, and sandboxes onto Omnara while keeping business-logic tools
and guardrails in your codebase. Leave original files intact until the user
confirms the migration works.

- If the Omnara MCP server is attached (`whoami`, `profiles_create`,
  `agents_launch`), use its tools instead of the CLI. Call `whoami` first; if
  unauthorized, ask the user to authorize the MCP server and retry before
  continuing.
- Otherwise use `npx omnara` (`--json` to parse IDs). Use
  `npx omnara <cmd> --help` or [docs.omnara.com](https://docs.omnara.com) on
  errors.

## 1. Choose target and connect to Omnara

First confirm whether the user is migrating to **Omnara Cloud** (default:
`<api-url>` = `https://api.omnara.com/v1`, `<web-origin>` =
`https://app.omnara.com`) or a **self-hosted** deployment (`<api-url>` =
`<origin>/api/v1`, `<web-origin>` = `<origin>`).

Run `npx omnara config` to check current URLs and any conflicting
`OMNARA_API_URL`, `OMNARA_ISSUER_URL`, or `OMNARA_API_KEY` environment
overrides (unset any pointing at the wrong deployment). If switching targets
(Cloud ↔ self-hosted), clear the saved token before changing URLs and logging
in so the previous deployment's token is never sent to the new origin:

```sh
npx omnara logout
npx omnara config --api-url <api-url> --issuer-url <web-origin>
npx omnara login
```

If already pointed at the chosen target with no conflicting env vars, run
`npx omnara whoami`; if not logged in, run `npx omnara login`. Always start
`npx omnara login` without piping output, keep it running, and immediately send
the user the printed URL and code. Wait until `npx omnara whoami` succeeds.

Note that `omnara config` only configures the CLI—it does not export
`OMNARA_API_URL` to app processes. Keep `<api-url>` for SDK `baseUrl` /
`OMNARA_API_URL` and `<web-origin>` for conversation links.

Select the org and project (`npx omnara whoami --json`,
`npx omnara projects list --org <org-id> --json`; ask only if ambiguous), save
the selection, and list what is actually granted (do not assume
`omnara-openrouter` or `default-pool` exist on self-hosted instances):

```sh
npx omnara config --org <org-id> --project <project-id>
npx omnara grant models list --json
npx omnara grant pools list --json
```

## 2. Inventory the OpenAI Agents project

Search for `agents` (`openai-agents`), `@openai/agents`, and Responses API
(`responses.create`, `previous_response_id`, `conversations`) imports and
inspect:

- `Agent` definitions (`name`, `instructions` / dynamic instruction functions, `model`, `model_settings`, `output_type`)
- Function tools (`@function_tool` / `tool(...)`, `needs_approval`, `is_enabled`, `input_guardrails` / `output_guardrails`)
- Hosted & local built-in tools (`WebSearchTool`, `FileSearchTool`, `CodeInterpreterTool`, `ShellTool`, `ApplyPatchTool`, `ComputerTool`, container `skills` / `domain_secrets`)
- MCP connections (`HostedMCPTool`, `MCPServerStreamableHttp`, `MCPServerSse`, `MCPServerStdio`, `require_approval`)
- Multi-agent orchestration (`agent.as_tool(...)` vs `handoffs` / `handoff(...)`, `input_filter`)
- Guardrails (`input_guardrails`, `output_guardrails`, `tool_guardrails`, `run_in_parallel`)
- State & sessions (`SQLiteSession`, `MemorySession`, `conversation_id`, `previous_response_id`, `to_input_list()`, `RunContextWrapper`, `RunState` interruption resume)
- Call sites (`Runner.run`, `Runner.run_sync`, `Runner.run_streamed`, `run(...)`, `withTrace` / `trace()`)

## 3. Confirm decisions

Summarize what you found and ask only unresolved choices in one message with
defaults, then wait for the reply:

1. **Models:** Use a granted Omnara model or connect the user's OpenAI API key
   via `npx omnara model-providers create --preset openai ...` + `models create`
   + `grant models add`.
2. **Function tools & runtime language:** Default to Omnara `type: custom` tools
   (served by `@omnara/sdk`'s `createCustomToolWorker` in TypeScript, or the
   REST tool-call/webhook endpoints in Python); alternative is an HTTP MCP
   server.
3. **Handoffs vs. subagents:** Confirm mapping `agent.as_tool()` to Omnara
   `subagents:` (`type: profile`) and decide whether `handoffs` should become
   delegated subagents, app-routed agents, or same-principal config swaps
   (`POST /agents/{id}/config`).
4. **Sandboxes, vector search & sessions:** Default to a granted pool
   (`default-pool` if listed) for `CodeInterpreterTool` / `ShellTool` /
   `ApplyPatchTool`. If using `FileSearchTool`, confirm keeping vector search
   behind a custom/MCP tool or replacing with `memory_stores` + `storage_search`.
   Confirm draining active conversations at cutover or seeding a summary in the
   first `createAgentInput`.

## 4. Mapping reference

| OpenAI Agents SDK | Omnara |
| --- | --- |
| `Agent(...)` | `agent.yaml` + profile (`aprf_…`). Put only trusted system rules in `instruction:`; never promote untrusted user/tenant text into `instruction:`. |
| `Runner.run()` / `run()` / `run_streamed()` | Verify `(conversationId, userId)` ownership, call `sdk.createAgent` once per conversation without `initial_input`, persist `conversationId -> agentID` first, send every message via `sdk.createAgentInput` (`Idempotency-Key: msg:${messageId}`), capture `agent_input.id`, correlate the matching `agent_input` event on `openAgentEventStream` to learn `turn_id` (optionally resuming from `after_sequence`), and render/stop only for that `turn_id` (including `cancel_current` and terminal `stop_reason`). |
| `@function_tool` / `tool(...)` | `tools.<name>: { type: custom, description, input_schema }` (JSON Schema from Pydantic/Zod) + `createCustomToolWorker` (or REST polling/webhooks). Authorize every action from the trusted `agentID`, never from a model-supplied ID alone. |
| `needs_approval` / `RunState` interruptions | `permission.mode: always_ask` (map callable predicates to `always_ask` or handler-side checks); resolve via `sdk.listAgentInteractions` / `sdk.resolveAgentInteraction` (add `include_subagents: true` when using subagents). |
| `HostedMCPTool`, `MCPServerStreamableHttp` / `Sse` / `Stdio` | `mcp.<server>` (`a-z0-9-`, no underscores; defaults to `always_ask`) + secret (`bearer`, `oauth`, `sigv4`). Wrap `stdio` servers in HTTP, convert to custom tools, or run on an attached machine. |
| `WebSearchTool` / `webSearchTool` | Explicit `web_search: {}` (+ `web_fetch: {}` if fetching pages) |
| `CodeInterpreterTool`, `ShellTool`, `ApplyPatchTool` | `machine_sources` (auto-adds `run_command`, process/machine/storage tools). Flag that `secret_env_overlay` exposes env vars to sandbox processes (unlike egress-proxy `domain_secrets`); keep credentials off machines via worker-side MCP auth or backend custom tools. |
| Container `skills` | `omnara skills create` → `skills: [skl_…]` |
| `FileSearchTool` (vector stores) | Custom tool / MCP server querying your vector store, or `memory_stores:` + `storage_search` (shared only; use custom tools or per-tenant `config_source` for private data) |
| `Sessions`, `conversation_id`, `previous_response_id` | Durable agent timeline (`agt_…`) + automatic compaction (`context_checkpoint`) |
| `agent.as_tool(...)` / `handoffs` | `subagents.<key>: { type: profile, profile }` (`as_tool`); peer `agents:`, delegated subagents, or same-principal `POST /agents/{id}/config` (`handoffs`). Never swap per-user secrets mid-conversation on a shared agent. |
| `input_guardrails` / `output_guardrails` / `tool_guardrails` | Keep blocking input/output checks at the app boundary (before `createAgentInput` / after `model_output`) and tool checks inside custom tool handlers. |
| `RunContextWrapper` / `context` | Persist `conversationId -> (userId, agentID)` in your app DB; authorize tools from `agentID`, and pass `actor` (requires an org API key, not a personal token) for attribution only. |
| `output_type` (structured output) | Validate final `model_output` text against your schema, or define a custom tool whose `input_schema` captures the structured payload. |
| Tracing (`withTrace`, `trace()`) | Project `POST /otel-exporters` + `traceparent` header |

## 5. Provision resources & port code

1. **Optional BYO OpenAI provider:** `npx omnara secrets create --owner-kind org --name openai-key --material-kind generic --material-value "<key>" --json`, `npx omnara model-providers create --name openai-prod --preset openai --credential-secret-id <sec-id> --json`, `npx omnara models create <mpc-id> --name <model> --provider-model-slug <slug> --json`, `npx omnara grant models add --configured-model-id <mdl-id>`.
2. **Secrets, skills & memory stores:** Create project secrets (`omnara secrets create` / `secrets mcp-oauth`). Before uploading any skill, check the exact collision key with `npx omnara skills list --owner-kind project --owner-project-id <project-id> --name <skill-name> --json` so existing live skills are not silently overwritten, then run `npx omnara skills create --owner-kind project --owner-project-id <project-id> --archive <dir> --json`. Create any shared memory stores with `npx omnara memory-stores create --name <name> --agent-access read_write --json`.
3. **Profiles (subagents first, then root):** Write `omnara/<agent-name>.yaml` (`version: v1`), check `npx omnara profiles list --name <name> --json` (confirm before updating an existing profile), then `npx omnara profiles create --name <name> --file <path> --json` or `npx omnara profiles update <id> --file <path> --json`. Create any scheduled jobs disabled with `npx omnara crons create --no-enabled ...`.
4. **Workers & callers:** In TypeScript, install `@omnara/sdk` (and `standardwebhooks` for webhooks) and configure `createOmnaraClient({ baseUrl: process.env.OMNARA_API_URL, auth })`—use an org API key (not a personal CLI token) whenever backend callers supply external `actor` identities. Wrap function tools in `createCustomToolWorker`, authorizing calls via `agentID`, deduplicating side effects by `toolCallID`, verifying raw webhook bodies with `verifyEventWebhook`, and running periodic paginated `worker.check()` passes. In Python, call the same Bearer-authenticated REST endpoints (`/agents`, `/inputs`, `/events/stream`, `/tool-calls`, `/interactions`) and verify Standard Webhooks signatures before handling tool calls. Authorize `(conversationId, userId)` first, launch once per conversation without `initial_input`, persist `conversationId -> agentID`, send every message via `createAgentInput`, and correlate `agent_input.id` → `turn_id` on the event stream (exiting on terminal `stop_reason` or `cancel_current`).

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --json
   ```
2. Inspect `npx omnara agents events list <agent-id> --json` and
   `npx omnara agents interactions list <agent-id> --json` to confirm tools,
   approvals, and subagents work.
3. Share `<web-origin>/projects/<project-id>/agents/<agent-id>`, list created
   resources/files and cutover steps, and note that original OpenAI Agents files
   remain untouched.
