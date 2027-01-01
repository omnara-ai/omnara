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
  `agents_launch`) **and** targets the user's chosen deployment (Cloud vs
  self-hosted), use its tools for every step they cover (call `whoami` first;
  if unauthorized, ask the user to authorize the MCP server and retry before
  continuing). Use `npx omnara` (`--json` to parse IDs) for steps the MCP
  server does not cover (such as skill uploads, memory stores, and
  `secrets mcp-oauth`).
- Otherwise use `npx omnara` (`--json` to parse IDs). Use
  `npx omnara <cmd> --help` or [docs.omnara.com](https://docs.omnara.com) on
  errors.

## 1. Choose target and connect to Omnara

First confirm whether the user is migrating to **Omnara Cloud** (default:
`<api-url>` = `https://api.omnara.com/v1`, `<web-origin>` =
`https://app.omnara.com`) or a **self-hosted** deployment (`<api-url>` =
`<origin>/api/v1`, `<web-origin>` = `<origin>`).

Run `npx omnara config` to check current URLs and check the shell for
`OMNARA_API_KEY`, `OMNARA_API_URL`, `OMNARA_ISSUER_URL`, or `OMNARA_PROJECT_ID`
overrides (without printing secret values; `omnara config` hides
`OMNARA_API_KEY` and `logout` only clears the saved file). Unset any conflicting
env vars. If switching targets (Cloud ↔ self-hosted), clear the saved token
before changing URLs and logging in so the previous deployment's token is never
sent to the new origin:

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
`OMNARA_API_URL` to app processes. Keep `<api-url>` (to pass as SDK `baseUrl`
when self-hosting) and `<web-origin>` for conversation links.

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
- MCP toolsets (`McpToolset`, `StreamableHTTPConnectionParams`, legacy `SseConnectionParams`, `StdioConnectionParams`, `tool_filter`)
- Multi-agent & workflows (`AgentTool`, `sub_agents` + `disallow_transfer_to_parent` / `disallow_transfer_to_peers`, `SequentialAgent`, `ParallelAgent`, `LoopAgent`, graph workflows)
- Sessions, state, memory & artifacts (`SessionService`, `Session.state` `app:`/`user:`/session/`temp:` keys, `MemoryService` / `VertexAiMemoryBankService` / RAG memory, `ArtifactService`)
- Code execution, skills & callbacks (`BuiltInCodeExecutor` / `ContainerCodeExecutor`, ADK `SKILL.md` skills, `before_agent` / `after_agent` / `before_model` / `after_model` / `before_tool` / `after_tool` / `on_tool_error` callbacks, plugins)
- Runners & servers (`Runner`, `InMemoryRunner`, `adk web` / `adk api_server`, Cloud Run / Agent Engine entrypoints)

## 3. Confirm decisions

Summarize what you found and ask only unresolved choices in one message with
defaults, then wait for the reply:

1. **Models:** Map each ADK model to a granted Omnara model. For Gemini models,
   default to a BYO provider created with `--preset gemini`, which calls the
   Gemini Interactions API directly (API format `gemini-interactions`) with a
   Gemini API key. `omnara-openrouter`, if granted, or another preset
   (`openrouter`, `openai`, `anthropic`, `openlake`, `trustedrouter`) also works. Do **not** point
   a custom `openai-chat-completions` provider directly at Google's Gemini
   endpoint for tool-calling Gemini 3+ models—Omnara's `openai-chat-completions` adapter does not forward
   `extra_content.google.thought_signature` on tool-call replay, which causes
   multi-step tool calling to fail with HTTP 400.
2. **Tools & runtime language:** Default to Omnara `type: custom` tools (using
   `@omnara/sdk`'s `createCustomToolWorker` in TypeScript, or Omnara's REST
   tool-call/webhook endpoints in Python/Go/Java); alternative is a Streamable
   HTTP MCP server.
3. **State, memory, artifacts & sessions:**
   - `sdk.createAgent` starts an empty timeline. Confirm draining active ADK
     sessions at cutover or seeding a summary in the first `createAgentInput`.
   - Separate shared `app:` state (Omnara `memory_stores:`) from private
     `user:` / session state (authorized custom tools or strictly per-user
     `config_source` store—never a shared per-tenant store, and never persist
     ephemeral `temp:` keys).
   - If using `VertexAiMemoryBankService` / RAG memory or versioned /
     cross-session `user:` `ArtifactService` lookups, confirm keeping them
     behind authorized custom tools / MCP servers.
4. **Workflows, callbacks & sandboxes:** Confirm keeping deterministic
   `SequentialAgent` / `ParallelAgent` / `LoopAgent` / graph orchestration in
   app code, flag any `before_model_callback` / `after_model_callback` that
   mutates or redacts intermediate tool-loop turns (not directly portable to
   the HTTP boundary), confirm async `subagents:` vs synchronous app-side
   orchestration for `AgentTool`, and confirm sandbox pool selection
   (`default-pool` if listed, custom pool, or BYO machine) for any
   `CodeExecutor`.

## 4. Mapping reference

| Google ADK | Omnara |
| --- | --- |
| `LlmAgent` / `Agent` | `agent.yaml` + profile (`aprf_…`). Put only trusted system rules in `instruction:`; never interpolate untrusted user/tenant `Session.state` values into `instruction:` (send them as agent input or fetch via authorized custom tools). |
| `Runner.run_async()` / `run()` | Authorize `(app_name, user_id, session_id)` and resolve an application-generated globally unique `record.id` (ADK `session_id` is not globally unique across users). Call `sdk.createAgent` once per `record.id` (`Idempotency-Key: session:${record.id}`) without `initial_input`, persist `record.id -> agentID` first, send every message via `sdk.createAgentInput` (`Idempotency-Key: msg:${messageId}`), capture `agent_input.id`, correlate the matching `agent_input` event on `openAgentEventStream` with a request deadline/signal to learn `turn_id` (optionally resuming from `after_sequence` keyed by `record.id`; replay same-key submission if unadmitted to detect backlog cancellation), and render/stop only for that `turn_id` (exiting on `cancel_current`, terminal `stop_reason`, or a newer opening turn superseding `turn_id`). |
| `FunctionTool` / plain functions | `tools.<name>: { type: custom, description, input_schema }` + `createCustomToolWorker` (or REST polling/webhooks). Authorize every action from the trusted `agentID`, never from a model-supplied ID alone. |
| `LongRunningFunctionTool` | Custom tool returning `{ outcome: 'deferred' }`, then posting the final result later via `POST /agents/{id}/tool-calls/{toolCallID}/result`. |
| `require_confirmation=True` | `permission.mode: always_ask` (map callable predicates to `always_ask` or handler-side checks); list open approvals with `sdk.listAgentInteractions` (passing `include_subagents: true` when using subagents) and resolve each via `sdk.resolveAgentInteraction` against that interaction's `agent_id`. |
| `tool_context.request_confirmation()` | Deferred custom tool (`{ outcome: 'deferred' }`) that collects and validates the human-approved payload bound to `toolCallID` before executing and posting the result. Reserve built-in `ask_question` strictly for non-authoritative clarification. |
| `McpToolset` (`StreamableHTTP`) | `mcp.<server>` (`a-z0-9-`, no underscores; defaults to `always_ask`) + secret (`bearer`, `oauth`, `sigv4`). Translate static `tool_filter` allowlists to `default_enabled: false` + explicit `tools.<name>.enabled: true` (dynamic filters need an authorized wrapper). |
| `McpToolset` (`Stdio` / legacy `SSE`) | Omnara's MCP client uses Streamable HTTP (`POST` JSON-RPC) and does not support legacy GET-SSE (`/sse`). Put `StdioConnectionParams` and `SseConnectionParams` servers behind a Streamable HTTP endpoint/adapter, convert to custom tools, or run `stdio` on an attached machine. |
| `google_search` / `load_web_page` | Explicit `web_search: {}` and `web_fetch: {}` |
| `CodeExecutor` | `machine_sources` (granted pool, custom pool, or BYO `omnarad`) |
| ADK Skills (`SKILL.md`) | `omnara skills create` → `skills: [skl_…]` |
| `SessionService` | Durable agent timeline (`agt_…`) + automatic compaction (`context_checkpoint`) |
| `Session.state` (`app:` / `user:` / session / `temp:`) | `memory_stores:` (`/memory/<store-name>/`) for shared `app:` state; authorized custom tools / app DB scoped strictly to that user or session (or a strictly single-user `config_source` store—never a shared per-tenant store) for private `user:` / session state; keep `temp:` ephemeral in memory per invocation. Pass `actor` (requires an org API key, not a personal token) for attribution only. |
| `MemoryService` (`VertexAiMemoryBankService`, RAG) | `memory_stores:` (`storage_search`) for shared files, or authorized custom tool / MCP server for private per-user semantic recall |
| `ArtifactService` (`GcsArtifactService`) | Omnara artifacts (immutable agent-scoped IDs) for simple per-conversation attachments; keep versioned or cross-session `user:` filename lookups behind an authorized custom tool |
| `AgentTool` | Async background delegation via `subagents.<key>: { type: profile, profile }` (completion reports arrive as steering inputs in a new turn). Use app-side orchestration or a `{ outcome: 'deferred' }` custom tool when the parent turn requires a synchronous return value. |
| `sub_agents` (transfers) | Default to app-side routing to a fresh isolated agent in multi-tenant apps (never use profile-level peer `agents:` / `agent_profile_ids`). Only allow explicit same-conversation peer `agent_ids`, or same-principal `POST /agents/{id}/config` when full transcript sharing is allowed (never swap per-user secrets mid-conversation on a shared agent). |
| `SequentialAgent`, `ParallelAgent`, `LoopAgent`, graphs | Keep deterministic orchestration in application code; invoke Omnara agents via SDK/REST for each LLM step. |
| Callbacks (`before_*` / `after_*`) & plugins | Run `before_agent` / `after_agent` at the app boundary (buffer instead of streaming raw `text_delta` if `after_agent` blocks output; note Omnara's timeline still records raw `model_output`), move `before_tool` / `after_tool` / `on_tool_error` into custom tool handlers, and map async observers to `POST /event-webhooks` and `POST /otel-exporters`. Flag `before_model_callback` / `after_model_callback` as not directly portable to the HTTP boundary—move enforceable checks to trusted custom tools/providers or keep that loop in app code. |
| `output_schema` / `output_key` | Validate final `model_output` text against your schema (or capture structured JSON via a custom tool) and store workflow outputs in your orchestrator. |

## 5. Provision resources & port code

1. **Optional BYO model provider:** Create an org secret (`npx omnara secrets create --owner-kind org ...`), create a supported provider (`npx omnara model-providers create --name <name> --preset gemini|openrouter|openai|anthropic|openlake|trustedrouter --credential-secret-id <sec-id> --json`), configure the model (`npx omnara models create <mpc-id> --name <model> --provider-model-slug <slug> --context-window-tokens <tokens> --json`), and grant it (`npx omnara grant models add --configured-model-id <mdl-id>`). For Gemini models use `--preset gemini`, not an `openai-chat-completions` provider pointed at Google's Gemini endpoint.
2. **Secrets, skills & memory stores:** Create project secrets with `omnara secrets create`. Before running `npx omnara secrets mcp-oauth`, check `npx omnara secrets list --owner-kind project --owner-project-id <project-id> --name <name> --json` (or use a fresh migration-specific name) because colliding names rotate the existing live OAuth secret. Before uploading any skill, check the exact collision key with `npx omnara skills list --owner-kind project --owner-project-id <project-id> --name <skill-name> --json` so existing live skills are not silently overwritten, then run `npx omnara skills create --owner-kind project --owner-project-id <project-id> --archive <dir> --json`. Create shared `app:` memory stores with `npx omnara memory-stores create --name <name> --agent-access read_write --json`.
3. **Profiles (subagents first, then root):** Write `omnara/<agent-name>.yaml` (`version: v1`), check `npx omnara profiles list --name <name> --json` (confirm before updating an existing profile), then `npx omnara profiles create --name <name> --file <path> --json` or `npx omnara profiles update <id> --file <path> --json`. Create any scheduled jobs disabled with `npx omnara crons create --no-enabled ...`.
4. **Workers & runners:** In TypeScript, install `@omnara/sdk` (and `standardwebhooks` for webhooks) and configure `createOmnaraClient({ auth })` (set `baseUrl` only when self-hosting)—use an org API key (not a personal CLI token) whenever backend callers supply external `actor` identities. Wrap `FunctionTool` handlers in `createCustomToolWorker` (return `{ outcome: 'deferred' }` for `LongRunningFunctionTool` and structured `request_confirmation()` flows), authorizing calls via `agentID`, deduplicating side effects by `toolCallID`, verifying raw webhook bodies with `verifyEventWebhook`, and running periodic paginated `worker.check()` passes. In Python, Go, or Java, call the same Bearer-authenticated REST endpoints (`/agents`, `/inputs`, `/events/stream`, `/tool-calls`, `/interactions`) and verify Standard Webhooks signatures before handling tool calls. Authorize `(app_name, user_id, session_id)` and resolve a globally unique `record.id`, launch once per `record.id` (`Idempotency-Key: session:${record.id}`) without `initial_input`, persist `record.id -> agentID`, send every message via `createAgentInput`, and correlate `agent_input.id` → `turn_id` on the event stream with a request deadline/signal (exiting on `cancel_current`, terminal `stop_reason`, or a newer opening turn superseding `turn_id`, and buffering instead of streaming raw `text_delta` when blocking `after_agent` checks apply).

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --activity-state idle --activity-state waiting_on_interaction --json
   ```
2. Inspect `npx omnara agents events list <agent-id> --json` and
   `npx omnara agents interactions list <agent-id> --json` to confirm multi-step
   tool calls (including tool-result follow-up turns), confirmations, and
   subagents work.
3. Share `<web-origin>/projects/<project-id>/agents/<agent-id>`, list created
   resources/files and cutover steps, and note that original ADK files remain
   untouched.
