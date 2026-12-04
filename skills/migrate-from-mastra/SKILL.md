---
name: migrate-from-mastra
description: Migrate an AI agent project from Mastra (@mastra/core) to Omnara. Use when the user asks to migrate from Mastra to Omnara, port Mastra agents, tools, memory, workspaces, or MCP connections to Omnara, or run /migrate-from-mastra.
---

# Migrate from Mastra to Omnara

Migrate an existing [Mastra](https://mastra.ai) TypeScript project
(`@mastra/core`, `@mastra/mcp`, `@mastra/memory`, workspaces, workflows, and
client callers) to Omnara: move agent definitions, durable execution, model
routing, MCP connections, permissions, sandboxes, and conversation history onto
Omnara while keeping your application's business-logic tools and deterministic
workflows in your codebase.

Keep the original Mastra files intact until the user confirms the migrated
Omnara setup works.

- If the Omnara MCP server is attached (tools such as `whoami`,
  `profiles_create`, and `agents_launch`), use the Omnara MCP tools for every
  step they cover instead of the CLI. Call `whoami` first; if it fails with an
  authorization error, ask the user to complete Omnara browser authorization for
  the MCP server, then call `whoami` again before continuing.
- Otherwise use `npx omnara` (`--json` to parse IDs). Run
  `npx omnara <command> --help` or check
  [docs.omnara.com](https://docs.omnara.com) if a command fails.
- Ask clarifying questions in one concise message with clear defaults, then wait
  for the reply.

## 1. Connect to Omnara

Run `npx omnara whoami`. If not logged in, start `npx omnara login` without
piping its output, keep it running while the user approves, and immediately send
the user both the printed URL and verification code. Do not continue until
`npx omnara whoami` succeeds.

Select the target org and project:
- List orgs with `npx omnara whoami --json` and projects with
  `npx omnara projects list --org <org-id> --json`.
- If there is one org and one project (or a project named `Default` or an
  existing selection in `npx omnara config`), use it and tell the user; ask only
  if ambiguous.
- Save the selection:

```sh
npx omnara config --org <org-id> --project <project-id>
```

Check available models and machine pools:

```sh
npx omnara grant models list --json
npx omnara grant pools list --json
```

## 2. Inventory the Mastra project

Search the repository for `@mastra/*` imports and inspect every component:

| Mastra construct | What to read |
| --- | --- |
| `new Mastra({ ... })` (`src/mastra/index.ts`) | Registered `agents`, `workflows`, `tools`, `memory`, `workspace`, `mcpServers`, `observability`, `server` |
| `new Agent({ ... })` | `id`, `name`, `instructions` (static string or function), `model` (and fallbacks), `tools`, `agents` (subagents), `workflows`, `memory`, `workspace`, `inputProcessors`, `outputProcessors` |
| `createTool({ ... })` | `id`, `description`, `inputSchema` (Zod), `outputSchema`, `requireApproval`, `resumeSchema`, `execute(inputData, context)` |
| `MCPClient` / `@mastra/connect` `tools()` | Server URLs vs `stdio` commands, auth headers/OAuth, `requireToolApproval`, tool allow/deny filters |
| `Memory` (`@mastra/memory`) | Thread/resource scoping, `lastMessages`, working memory template, observational memory, semantic recall (vector store), storage adapter (LibSQL/Postgres) |
| `Workspace` (`@mastra/core/workspace`) | `LocalFilesystem`, `LocalSandbox`, `WORKSPACE_TOOLS` permissions (`enabled`, `requireApproval`), workspace skills |
| `AgentController` / supervisor `agents` / `forked` | Subagent definitions, `allowedWorkspaceTools`, `defaultModelId`, `forked: true`, delegation hooks |
| `createWorkflow` | `.then()`, `.branch()`, `.parallel()`, `suspend()` / `resume()`, steps that call agents vs pure deterministic TypeScript |
| Call sites | `mastra.getAgent(...)`, `.generate()`, `.stream()`, `approveToolCall` / `declineToolCall`, Mastra client SDK, Next.js/Hono/Express routes, Slack/Discord bots |

## 3. Confirm migration decisions

Share a short summary of the inventory and ask only what cannot be inferred, in
one message with clear defaults:

1. **Models:** Map each Mastra `model` string (e.g. `openai/gpt-6-sol`,
   `anthropic/claude-fable-5.2`) to a granted Omnara model (or confirm adding a
   BYO model provider).
2. **`createTool` execution:**
   - **Omnara custom tools (default):** Declare each tool under `tools:` with
     `type: custom` and serve its existing `execute` logic from a TypeScript
     worker using `createCustomToolWorker` from `@omnara/sdk` (webhook or SSE +
     periodic `worker.check()`).
   - **MCP server:** If the project already exposes a Mastra `MCPServer` over
     HTTP (or wants a shared tool service), attach it under `mcp:` instead.
3. **Memory & semantic recall:**
   - Thread history moves to Omnara's durable agent timeline automatically.
   - Working/observational memory moves to an Omnara **memory store**
     (`memory_stores:` in `agent.yaml`).
   - If the project uses vector-backed **semantic recall**, confirm whether to
     expose vector search as a custom tool / MCP tool or replace it with
     `storage_search` over Markdown files in an Omnara memory store.
4. **Workspaces & sandboxes:** Map `LocalSandbox` / `LocalFilesystem` to
   `default-pool` (default), a custom sandbox pool, or a BYO machine via
   `omnarad`.
5. **Workflows (`createWorkflow`):** Confirm keeping deterministic multi-step
   control flow in TypeScript (calling Omnara agents via `@omnara/sdk` for LLM
   steps) while moving open-ended agent loops and subagents onto Omnara.

Wait for the user's reply before creating resources or modifying app code.

## 4. Concept mapping

| Mastra | Omnara | Notes |
| --- | --- | --- |
| `new Agent({ id, instructions, model })` | Immutable config (`agent.yaml`) + named **profile** (`aprf_…`) | Keep configs as versioned YAML files in git; update profiles via `omnara profiles update`. |
| `agent.generate()` / `agent.stream()` | `sdk.createAgent` + `sdk.createAgentInput` + `openAgentEventStream` | Omnara owns the agent loop, retries, and Postgres-backed event log. Streaming resumes with `Last-Event-ID`. |
| `createTool({ id, description, inputSchema, execute })` | `tools.<name>: { type: custom, description, input_schema }` + `createCustomToolWorker` | Convert Zod `inputSchema` to JSON Schema (`z.toJSONSchema(schema)` in Zod v4 or `zod-to-json-schema`). Keep business logic in your backend. |
| `requireApproval: true` / `suspend()` | `permission: { mode: always_ask }` (tool approvals) or built-in `ask_question` tool (structured human input) | Resolve with `sdk.resolveAgentInteraction`; `Deny` accepts an optional reason string passed back to the model (equivalent to `declineToolCall({ reason })`). |
| `MCPClient` (HTTP / Streamable HTTP) | `mcp.<server>` in `agent.yaml` + secret (`bearer`, `oauth`, `sigv4`) | Server names cannot contain underscores (`a-z0-9-`). For `stdio` MCP servers, expose over Streamable HTTP, wrap as custom tools, or run as a CLI on an attached machine. |
| `requireToolApproval` on `MCPClient` / `tools()` | `mcp.<server>.permission.mode: always_ask` + per-tool `permission.mode` overrides | MCP tools default to `always_ask` in Omnara. Use `default_enabled: false` with explicit `enabled: true` for allowlists. |
| `Memory` thread history (`thread`, `lastMessages`) | Omnara agent timeline (`agent_id` = conversation thread) + automatic compaction (`context_checkpoint`) | Map your app's thread ID to an `agt_…` ID in your database. |
| `Memory` `resourceId` / multi-user threads | **Actors** (`actor: { provider_tenant_id, provider_user_id }`) on `initial_input`, `inputs`, and `interactions` | Attributes messages and approvals to end users when relayed by a backend API key. |
| Working / observational memory | **Memory stores** (`memory_stores:` in `agent.yaml`) | Mounted at `/memory/<store-name>/` with `storage_read`, `storage_write`, `storage_search`, `storage_list`. |
| Semantic recall (vector DB) | Custom tool or MCP server querying your vector DB | Or use `storage_search` (ripgrep) over Markdown notes in a memory store. |
| `Workspace` (`LocalFilesystem`, `LocalSandbox`) | `machine_sources` (`machine_pool_name` or `machine_name`) | Automatically enables `run_command`, process tools, machine tools, and `storage_upload`/`storage_download`. |
| Workspace skills | Omnara **Skills** (`omnara skills create`, `skl_…`) attached under `skills:` | Loaded lazily via the built-in `skill` tool. |
| Supervisor `agents` / `AgentController` `subagents` | `subagents.<key>: { type: profile, profile: <name> }` | `forked: true` maps to `type: self`. Peer communication uses `agents:` (`agent_ids`, `agent_profile_ids`, or `all_project_agents: true`). |
| `CostGuardProcessor` | Organization / project / profile / agent **Budgets** (`omnara budgets`) | Input/output processors for custom validation stay in your app before `createAgentInput` or inside custom tool handlers. |
| Signals (in-flight steering) | `POST /agents/{id}/inputs` with `delivery_mode: "steering"` | Delivered at the next model call; set `cancel_open_interactions: true` to supersede pending prompts. |
| `createWorkflow` | Keep deterministic orchestration in TypeScript; invoke Omnara agents via `@omnara/sdk` | For agent-invoked workflows, register the workflow runner as a custom tool (return `{ outcome: 'deferred' }` for long-running jobs and submit the result when done). |
| Mastra observability / OTel | Project OTel exporters (`POST /otel-exporters`) + `traceparent` header | Exports GenAI-semantic OTel traces to OTLP/HTTP, Langfuse, Braintrust, or LangSmith. |

## 5. Provision Omnara resources

Create resources in dependency order:

1. **Secrets** (for MCP auth, BYO model providers, or `secret_env_overlay`):
   ```sh
   npx omnara secrets create \
     --owner-kind project \
     --owner-project-id <project-id> \
     --name <secret-name> \
     --material-kind generic \
     --material-value "<value>" \
     --json
   ```
   Use `npx omnara secrets mcp-oauth --owner-kind project --owner-project-id <project-id> --name <name> --mcp-url <url> --json`
   for OAuth MCP servers.
2. **Skills** (if the Mastra workspace had skills): package each as
   `<skill-name>/SKILL.md` with frontmatter `name` and `description`, then run:
   ```sh
   npx omnara skills create \
     --owner-kind project \
     --owner-project-id <project-id> \
     --archive <path-to-skill-dir> \
     --json
   ```
3. **Memory stores** (if migrating working/observational memory):
   ```sh
   npx omnara memory-stores create \
     --name <store-name> \
     --description "<purpose>" \
     --agent-access read_write \
     --json
   ```
4. **Agent configs & profiles:**
   - Write one YAML file per Mastra `Agent` (for example
     `omnara/<agent-id>.yaml`).
   - Create subagent profiles first, then supervisor/root profiles that reference
     them under `subagents:`.
   - Create or update each profile:
     ```sh
     npx omnara profiles list --name <profile-name> --json
     npx omnara profiles create --name <profile-name> --file omnara/<agent-id>.yaml --json
     # or if it already exists:
     npx omnara profiles update <profile-id> --file omnara/<agent-id>.yaml --json
     ```
5. **Budgets & tracing** (optional, if replacing `CostGuardProcessor` or Mastra
   OTel): configure `omnara budgets` and project OTel exporters.

## 6. Rewrite application callers and custom-tool worker

1. Install `@omnara/sdk` (and `standardwebhooks` if handling custom tools over
   webhooks):
   ```sh
   npm install @omnara/sdk
   ```
2. **Custom tool worker:** Create a worker module that wraps your existing tool
   implementations with `createCustomToolWorker({ client, path: { orgID, projectID }, tools })`:
   - Re-use the same Zod schemas to validate inputs inside handlers if desired.
   - Drive `worker.handle(update)` from a signature-verified Omnara event
     webhook (`event_types: ["tool_call_update"]`) or SSE stream, plus a
     periodic `worker.check()` recovery loop.
   - For long-running tools or suspended workflows, return
     `{ outcome: 'deferred' }` and call `sdk.submitToolCallResult` when the
     background job finishes.
3. **Replace `.generate()` / `.stream()` call sites:**
   - On the first message for a thread, call `sdk.createAgent` with the
     profile ID, an `Idempotency-Key`, and `initial_input` (including `actor`
     for end users), and save `threadId -> agentId`.
   - On follow-up messages, call `sdk.createAgentInput` with
     `delivery_mode: 'queued'` (or `'steering'` to replace Mastra signals).
   - Stream live output with `openAgentEventStream` (`stream_deltas: true`),
     replacing previews when completed `model_output` events arrive.
   - Replace `approveToolCall` / `declineToolCall` with
     `sdk.listAgentInteractions` and `sdk.resolveAgentInteraction`.
4. **Keep deterministic `createWorkflow` graphs** in TypeScript, swapping
   agent-calling steps to launch/message an Omnara agent and wait for its turn
   output.

## 7. Verify the migration

1. Start the custom-tool worker (if created).
2. Launch a test agent from the migrated profile:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<profile-name>-migration-test" --message "<test prompt>" --json
   ```
3. Verify end-to-end:
   - Wait for completion or inspect events:
     ```sh
     npx omnara agents wait <agent-id> --json
     npx omnara agents events list <agent-id> --json
     ```
   - Confirm custom tools execute and return results, approval-gated tools open
     an interaction (`npx omnara agents interactions list <agent-id> --json`),
     and memory/subagents behave as expected.
4. Print the conversation link
   `https://app.omnara.com/projects/<project-id>/agents/<agent-id>` and summarize:
   - Created Omnara profiles, secrets, skills, memory stores, and webhooks.
   - New/updated files in the repository.
   - Any manual follow-ups (e.g., migrating historical thread records if needed,
     connecting Slack/Discord/GitHub integrations, or removing `@mastra/*`
     dependencies once verified).
