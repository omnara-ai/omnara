---
name: migrate-from-google-adk
description: Migrate a Google Agent Development Kit (google-adk / @google/adk / adk-go / adk-java) project to Omnara. Use when the user asks to migrate from Google ADK to Omnara or run /migrate-from-google-adk.
---

# Migrate from Google ADK to Omnara

Port a [Google Agent Development Kit (ADK)](https://adk.dev) project
(`google-adk` Python, `@google/adk` TypeScript, Go, Java, or Kotlin) to Omnara:
move `LlmAgent` configs, durable session timelines, confirmations, MCP toolsets,
skills, and code-execution sandboxes onto Omnara while keeping business-logic
tools and deterministic workflow orchestration in your codebase. Leave original
ADK files intact until the user confirms the migration works.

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

## 2. Inventory the Google ADK project

Search for `google.adk`, `@google/adk`, `google.golang.org/adk`, or
`com.google.adk` imports and `root_agent` definitions, and inspect:

- `LlmAgent` / `Agent` (`name`, `model`, `instruction` / `global_instruction` / `{state}` templates, `generate_content_config`, `output_schema`, `output_key`, `planner`)
- Tools (`FunctionTool`, `LongRunningFunctionTool`, `require_confirmation`, `tool_context.request_confirmation`, `google_search`, `load_web_page`, `OpenAPIToolset`)
- MCP toolsets (`McpToolset`, `StreamableHTTPConnectionParams`, `SseConnectionParams`, `StdioConnectionParams`, `tool_filter`)
- Multi-agent & workflows (`AgentTool`, `sub_agents` + `disallow_transfer_to_parent` / `disallow_transfer_to_peers`, `SequentialAgent`, `ParallelAgent`, `LoopAgent`, graph workflows)
- Sessions, state, memory & artifacts (`SessionService`, `Session.state` `app:`/`user:`/session keys, `MemoryService` / `VertexAiMemoryBankService` / RAG memory, `ArtifactService`)
- Code execution, skills & callbacks (`BuiltInCodeExecutor` / `ContainerCodeExecutor`, ADK `SKILL.md` skills, `before_agent` / `after_agent` / `before_model` / `after_model` / `before_tool` / `after_tool` / `on_tool_error` callbacks, plugins)
- Runners & servers (`Runner`, `InMemoryRunner`, `adk web` / `adk api_server`, Cloud Run / Agent Engine entrypoints)

## 3. Confirm decisions

Summarize what you found and ask only unresolved choices in one message with
defaults, then wait for the reply:

1. **Models:** Map each ADK model to a granted Omnara model (e.g. via
   `omnara-openrouter`), or connect a custom OpenAI-compatible Gemini provider
   (`--api-format openai-chat-completions --base-url https://generativelanguage.googleapis.com/v1beta/openai --endpoint-path /chat/completions --auth-kind bearer_token`)
   or another BYO provider.
2. **Tools & runtime language:** Default to Omnara `type: custom` tools (using
   `@omnara/sdk`'s `createCustomToolWorker` in TypeScript, or Omnara's REST
   tool-call/webhook endpoints in Python/Go/Java); alternative is an HTTP MCP
   server.
3. **State, memory & sessions:**
   - `sdk.createAgent` starts an empty timeline. Confirm draining active ADK
     sessions at cutover or seeding a summary in the first `createAgentInput`.
   - Separate shared `app:` state (Omnara `memory_stores:`) from private
     `user:` / session state (authorized custom tools or per-tenant
     `config_source` store—a profile's `memory_stores:` is not partitioned by
     `actor`).
   - If using `VertexAiMemoryBankService` / RAG memory, confirm keeping semantic
     recall behind a custom/MCP tool or replacing with `storage_search` over
     memory store files.
4. **Workflows & sandboxes:** Confirm keeping deterministic `SequentialAgent` /
   `ParallelAgent` / `LoopAgent` / graph orchestration in app code while calling
   Omnara agents for LLM steps, and confirm sandbox pool selection (`default-pool`
   if listed, custom pool, or BYO machine) for any `CodeExecutor`.

## 4. Mapping reference

| Google ADK | Omnara |
| --- | --- |
| `LlmAgent` / `Agent` | `agent.yaml` + profile (`aprf_…`). Put only trusted system rules in `instruction:`; never interpolate untrusted user/tenant `Session.state` values into `instruction:` (send them as agent input or fetch via authorized custom tools). |
| `Runner.run_async()` / `run()` | Verify `(sessionId, userId)` ownership, call `sdk.createAgent` once per session without `initial_input`, persist `sessionId -> agentID` first, send every message via `sdk.createAgentInput` (`Idempotency-Key: msg:${messageId}`), capture `agent_input.id`, correlate the matching `agent_input` event on `openAgentEventStream` to learn `turn_id` (optionally resuming from `after_sequence`), and render/stop only for that `turn_id` (including `cancel_current` and terminal `stop_reason`). |
| `FunctionTool` / plain functions | `tools.<name>: { type: custom, description, input_schema }` + `createCustomToolWorker` (or REST polling/webhooks). Authorize every action from the trusted `agentID`, never from a model-supplied ID alone. |
| `LongRunningFunctionTool` | Custom tool returning `{ outcome: 'deferred' }`, then posting the final result later via `POST /agents/{id}/tool-calls/{toolCallID}/result`. |
| `require_confirmation=True` / `request_confirmation()` | `permission.mode: always_ask` (boolean confirmation; map callable predicates to `always_ask` or handler-side checks) or built-in `ask_question` (structured payloads); resolve via `sdk.resolveAgentInteraction` (add `include_subagents: true` for multi-agent setups). |
| `McpToolset` (`StreamableHTTP` / `SSE` / `Stdio`) | `mcp.<server>` (`a-z0-9-`, no underscores; defaults to `always_ask`) + secret (`bearer`, `oauth`, `sigv4`). Wrap `StdioConnectionParams` servers in HTTP, convert to custom tools, or run on an attached machine. |
| `google_search` / `load_web_page` | Explicit `web_search: {}` and `web_fetch: {}` |
| `CodeExecutor` | `machine_sources` (granted pool, custom pool, or BYO `omnarad`) |
| ADK Skills (`SKILL.md`) | `omnara skills create` → `skills: [skl_…]` |
| `SessionService` | Durable agent timeline (`agt_…`) + automatic compaction (`context_checkpoint`) |
| `Session.state` (`app:` vs `user:` / session) | `memory_stores:` (`/memory/<store-name>/`) for shared `app:` state; authorized custom tools (keyed by trusted `agentID`) or per-tenant `config_source` store for private `user:` / session state. Pass `actor` (requires an org API key, not a personal token) for attribution only. |
| `MemoryService` (`VertexAiMemoryBankService`, RAG) | `memory_stores:` (`storage_search`) for shared files, or authorized custom tool / MCP server for private semantic recall |
| `ArtifactService` (`GcsArtifactService`) | Omnara artifacts (inline input attachments & `storage_upload` from machines) or `memory_stores:` |
| `AgentTool` / `sub_agents` (transfers) | `subagents.<key>: { type: profile, profile }` (`AgentTool` / specialist delegation); peer `agents:`, delegated subagents, or same-principal `POST /agents/{id}/config` (`sub_agents` transfers). Never swap per-user secrets mid-conversation on a shared agent. |
| `SequentialAgent`, `ParallelAgent`, `LoopAgent`, graphs | Keep deterministic orchestration in application code; invoke Omnara agents via SDK/REST for each LLM step. |
| Callbacks (`before_*` / `after_*`) & plugins | Keep blocking `before_agent`/`before_model`/`after_model` checks at your app boundary and `before_tool`/`after_tool`/`on_tool_error` logic inside custom tool handlers; map async observers to `POST /event-webhooks` and `POST /otel-exporters`. |
| `output_schema` / `output_key` | Validate final `model_output` text against your schema (or capture structured JSON via a custom tool) and store workflow outputs in your orchestrator. |

## 5. Provision resources & port code

1. **Optional BYO model provider:** Create an org secret (`npx omnara secrets create --owner-kind org ...`), create the provider (`npx omnara model-providers create --name gemini --api-format openai-chat-completions --base-url https://generativelanguage.googleapis.com/v1beta/openai --endpoint-path /chat/completions --auth-kind bearer_token --credential-secret-id <sec-id> --json`, or `--preset openrouter|openai|anthropic`), configure the model (`npx omnara models create <mpc-id> --name <model> --provider-model-slug <slug> --json`), and grant it (`npx omnara grant models add --configured-model-id <mdl-id>`).
2. **Secrets, skills & memory stores:** Create project secrets (`omnara secrets create` / `secrets mcp-oauth`). Before uploading any skill, check the exact collision key with `npx omnara skills list --owner-kind project --owner-project-id <project-id> --name <skill-name> --json` so existing live skills are not silently overwritten, then run `npx omnara skills create --owner-kind project --owner-project-id <project-id> --archive <dir> --json`. Create shared memory stores with `npx omnara memory-stores create --name <name> --agent-access read_write --json`.
3. **Profiles (subagents first, then root):** Write `omnara/<agent-name>.yaml` (`version: v1`), check `npx omnara profiles list --name <name> --json` (confirm before updating an existing profile), then `npx omnara profiles create --name <name> --file <path> --json` or `npx omnara profiles update <id> --file <path> --json`. Create any scheduled jobs disabled with `npx omnara crons create --no-enabled ...`.
4. **Workers & runners:** In TypeScript, install `@omnara/sdk` (and `standardwebhooks` for webhooks) and configure `createOmnaraClient({ baseUrl: process.env.OMNARA_API_URL, auth })`—use an org API key (not a personal CLI token) whenever backend callers supply external `actor` identities. Wrap `FunctionTool` handlers in `createCustomToolWorker` (return `{ outcome: 'deferred' }` for `LongRunningFunctionTool`), authorizing calls via `agentID`, deduplicating side effects by `toolCallID`, verifying raw webhook bodies with `verifyEventWebhook`, and running periodic paginated `worker.check()` passes. In Python, Go, or Java, call the same Bearer-authenticated REST endpoints (`/agents`, `/inputs`, `/events/stream`, `/tool-calls`, `/interactions`) and verify Standard Webhooks signatures before handling tool calls. Authorize `(sessionId, userId)` first, launch once per session without `initial_input`, persist `sessionId -> agentID`, send every message via `createAgentInput`, and correlate `agent_input.id` → `turn_id` on the event stream (exiting on terminal `stop_reason` or `cancel_current`).

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --json
   ```
2. Inspect `npx omnara agents events list <agent-id> --json` and
   `npx omnara agents interactions list <agent-id> --json` to confirm tools,
   confirmations, and subagents work.
3. Share `<web-origin>/projects/<project-id>/agents/<agent-id>`, list created
   resources/files and cutover steps, and note that original ADK files remain
   untouched.
