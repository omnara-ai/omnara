---
name: migrate-from-foundry-agent-service
description: Migrate Microsoft Foundry Agent Service prompt agents (standard or Microsoft Copilot harness), including their tools, skills, knowledge, routines and callers, to Omnara. Use when the user asks to migrate from Microsoft Foundry, Azure AI Foundry or Foundry Agent Service to Omnara or run /migrate-from-foundry-agent-service.
---

# Migrate from Foundry Agent Service to Omnara

Port [Foundry Agent Service](https://learn.microsoft.com/azure/foundry/agents/overview)
prompt agents and the code that calls them. Only read from Foundry, and leave every Azure
resource and source file intact.

Use `npx omnara` (`--json` to parse IDs), or the Omnara MCP server if it is attached
**and** targets the user's deployment (call `whoami` first). On errors, try
`npx omnara <cmd> --help` or [docs.omnara.com](https://docs.omnara.com).

**Scope:** agents whose `definition.kind` is `prompt`, with or without the Copilot harness.
For `hosted` agents, use the OpenAI Agents or Google ADK migration skill if it fits.
Workflow and voice agents are out of scope.

## 1. Choose target and connect

Confirm **Omnara Cloud** (default: `<api-url>` = `https://api.omnara.com/v1`,
`<web-origin>` = `https://app.omnara.com`) or **self-hosted** (`<origin>/api/v1` and
`<origin>`). Check `npx omnara config`, and unset conflicting `OMNARA_*` variables without
printing secrets: they override the login. Switching targets affects every terminal on the
machine, so ask first, and log out before changing URLs:

```sh
npx omnara logout
npx omnara config --api-url <api-url> --issuer-url <web-origin>
npx omnara login
```

Run `npx omnara login` without piping its output, keep it running, and send the user the
printed URL and code. Continue once `npx omnara whoami` succeeds.

Select the org and project (`npx omnara projects list --org <org-id> --json`; ask only if
ambiguous). **Name them on every command, as shown below**: otherwise the CLI uses its
saved default, which may be another project. List what is granted:

```sh
npx omnara grant models list --org <org-id> --project <project-id> --json
npx omnara grant pools list --org <org-id> --project <project-id> --json
```

For Foundry, check `az account show`, or ask the user to run `az login`. Reading needs the
**Foundry User** role on the project.

## 2. Export and inventory the Foundry agent

Export the live agent with `scripts/export_foundry.py` from this skill's folder: `azure.yaml`
can be out of date, and some `azd ai … list` commands print nothing for resources that
exist. If the folder isn't available locally, download the script from
https://raw.githubusercontent.com/omnara-ai/omnara/main/skills/migrate-from-foundry-agent-service/scripts/export_foundry.py.
It only reads from Foundry, and needs [uv](https://docs.astral.sh/uv/):

```sh
uv run export_foundry.py <project-endpoint> <agent-name> <output-folder>
```

Fix a failed read or report it as unknown. Then check which version the callers use: the
agent's own endpoint, which `get_openai_client(agent_name=…)` calls, follows
`agent_endpoint.version_selector`, but an `agent_reference` without a `version` always runs
the latest. If they differ, ask which to migrate. Record:

- `instructions`, `structured_inputs`, output format, and `model`, which is a
  **deployment name**: find the real model in `deployments.json`
- Reasoning effort. If unset, tell the user it may differ from Omnara's default
  (`effective_reasoning` in `grant models list`)
- `rai_config`: names an Azure policy. Read its filters and network rules with `az rest`.
  The deployment's own filter is `raiPolicyName` in
  `az cognitiveservices account deployment list`
- `microsoft_copilot_toolset_preview`: `filesystem_read`, `filesystem_write`, `shell`,
  `web` and `subagents` are **all on** unless `default_config` or `configs` says otherwise
- Each `mcp` tool: URL, `allowed_tools`, `require_approval`, connection. The export hides
  which header carries the key, so test it, and compare the server's `tools/list` with
  `allowed_tools`
- `function` tools and **the client code that answers them**: Foundry stores only the
  schema
- `file_search` stores, skills, toolboxes and routines with their enabled state. Match
  toolbox MCP URLs to the selected agent version. Resolve shell `skill_id` references
  against the project skills and check the exported archive versions.
- Call sites: `agent_reference`, `get_openai_client(agent_name=…)`, `responses.create`,
  `conversations`, `previous_response_id`, `mcp_approval_response`, `function_call_output`

## 3. Confirm decisions

Summarize what you found and what has no equivalent. Ask only unresolved choices, in one
message with defaults:

1. **Model:** default to the same one. If no granted model uses that Azure deployment
   (`base_url` in `npx omnara model-providers list --org <org-id> --json`), offer to
   connect it.
2. **Secrets:** ask for each MCP credential in a file or environment variable, never in
   chat.
3. **Caller key:** only an org admin can create one, in the dashboard: **All projects →
   Access → API Tokens**, `member` role, then `operator` on the project. Ask for it now.
4. **Function tools:** default to answering them where the original does. Runs started
   elsewhere (cron, dashboard) then wait forever, unless the tool sets `timeout_seconds`.
5. **Subagents:** `type: self` gives them every tool of the parent, including writes that
   run without approval. Default to `type: profile` with only the tools they need.
   Propose a limit too: Foundry shows none.
6. **File search:** default to a read-only memory store for a few text files. Omnara
   matches text, not meaning, so keep a vector search behind a tool for the rest.
7. **Machine:** default to a granted pool if the agent uses shell, file tools, code
   interpreter or skill scripts. Its shell may reach the internet even if `web` is off. Ask
   how long an approval can take, since step 5 needs it.
8. **Live conversations** don't move. Default to letting them finish on Foundry.

## 4. Mapping reference

| Foundry | Omnara |
| --- | --- |
| `instructions`, `model`, `reasoning.effort` | `instruction:`, `model: { provider_config, name, reasoning: { effort } }` |
| `{{placeholders}}` | Trusted values: a config per launch (`config_source`, which needs project manage rights, not `operator`). Untrusted: in the message, never in `instruction:` |
| Harness `shell`, `filesystem_*`; code interpreter | `machine_sources` with a pool. If `shell` was off, ask before widening access |
| `shell` without Copilot, including toolbox skills | Isolate the machine, attach skills and stage files and dependencies. Test a script, `run_command` approvals and the source network restrictions. Keep a restricted executor if needed. |
| Harness `web` (only fetches URLs) | `web_fetch: {}`, if it was on |
| Web search tool | `web_search: {}` |
| Grounding with Bing Search or Bing Custom Search | Confirm any switch to `web_search`. Use a custom tool to enforce provider or domain policies. Check citations and allowed domains. |
| Computer use | Wrap an isolated desktop driver as a custom tool. Return screenshots to a vision model. Preserve safety checks. Test an allowed click and a denied sensitive action. |
| Browser automation | Wrap Playwright in a custom tool. Isolate contexts per user and chat, keep credentials server-side and restrict sites. Test cookie isolation and denied submissions. |
| Image generation | Call the deployment with scoped access. Return `media` with `media_type` and base64 `data`. Render the `media_ref` artifact and test cross-user denial. |
| Azure Functions | Give the worker scoped queue access. Map `CorrelationId` to agent and tool call. Preserve HTTP trigger auth where applicable. Test out-of-order replies and denial before dispatch. |
| Harness `subagents` | `subagents:` + `max_subagents`. Reports arrive in a later turn |
| `mcp` tool | `mcp.<server>` (`a-z0-9-` only). Tools become `mcp__<server>__<tool>`, max 64 characters |
| `allowed_tools` | `default_enabled: false` + `tools.<name>.enabled: true`. **Missing or empty means every tool is allowed**: ask before exposing them all |
| `require_approval` | `permission.mode` per tool: `always` or missing → `always_ask`, `never` → `always_allow`. It may list `tool_names` under each: a tool in neither list gets `always_ask` |
| `function` tool | `tools.<name>: { type: custom, description, input_schema }` + code that answers it. Names can't contain `-`: rename and tell the user |
| `file_search` | Memory store with `access: read` at `/memory/<store>/…`, or a tool |
| `skills` | `omnara skills create` → `skills: [skl_…]`. Versions can't be pinned |
| Toolboxes | Their MCP servers, tools and skills. They return `require_approval` without enforcing it, so set each `permission.mode` yourself |
| Foundry Memory | No automatic equivalent. **Untested:** export to a memory store. Never put several users in one store |
| MCP key as `Authorization: Bearer …` | `generic` secret **without** `Bearer `, + `auth: { type: bearer, secret_id }` |
| MCP `oauth2` | `omnara secrets mcp-oauth` + `auth: { type: oauth, secret_id }`. Foundry signs in each end user, but **everyone using a profile shares its secret**: with several users, use a config per user or a custom tool |
| MCP key elsewhere, Entra identity, OpenAPI, Azure AI Search, A2A, SharePoint, Fabric | Proxy, MCP server or custom tool with its own least-privilege credential |
| Content filters | A filter set on the Azure deployment still applies if Omnara calls that deployment. Report an agent-level `rai_config` as a gap |
| Network rules, output schema | A pool provider that supports network rules; a check in your app. Otherwise report a gap |
| Routine: `schedule` | `omnara crons create` |
| Routine: `timer` | An input with `scheduled_for`, on an agent that already exists |
| Routine: GitHub issue, Teams message | No such trigger. Start the agent from your own webhook handler |
| `conversations` | One agent per conversation. Save which agent belongs to which conversation |
| `previous_response_id` | Store the agent ID per authenticated user and chat. Check ownership before `sdk.createAgentInput`. Test recall and deny another user's resume attempt. Flag branches from older replies. |

**Instruction edits.** Don't add, drop or reword rules. In the instruction, skills and
routine prompts, replace `<server>___<tool>` with `mcp__<server>__<tool>` and fixed paths
such as `/home/session/…` with relative ones. Leave bare tool names as they are. Then add the notes that apply, word for
word, and give the user a diff:

- **File search:** "File search: list the files with `storage_list` at
  `/memory/<store>/**`, search them with `storage_search` (exact text; try several words,
  and pass only options such as `-i` and `-e`), then read the file with `storage_read`
  until `has_more` is false."
- **Subagents whose results the agent needs:** "`spawn_agent` returns at once, and each
  report arrives later as its own message, which starts your next turn. After starting
  the subagents, call no other tool: end your turn with one line saying what you are
  waiting for. Do the same if one report arrives while another is missing. Don't repeat
  their work."
- **Skills with scripts:** "The `skill` tool gives the skill's folder as a path with
  `$OMNARA_HOME` and `*`. Start each command that uses it with `cd <that path> &&`, with
  no quotes around the path and without storing it in a variable, so that the shell
  expands it. Save your own files in `/workspace` and give their full path. If the tool
  says no machine is attached, load the skill again before running a script."

A subagent doesn't see the parent's instruction. Give its profile a short one that repeats
the parent's safety rules, and no `machine_sources` unless it needs a shell: it would share
the parent's machine.

## 5. Provision resources and port code

Before each create, look for the same name with the matching `list` command: a second
create can replace a live resource. Steps 3 and 4 start from the `agent.yaml` and
`caller.py` examples in the guide, so read it now:
https://raw.githubusercontent.com/omnara-ai/omnara/main/docs/migrate/foundry-agent-service.mdx

1. **Model, only to connect the Azure deployment:** needs key access on the Foundry
   resource (`disableLocalAuth` is not `true`). Ask before storing the key: it opens every
   deployment there. Ignore a `model_catalog` error on the second command.
   ```sh
   npx omnara secrets create --org <org-id> --owner-kind org --name <name> --material-kind generic --material-value "$AZURE_MODEL_KEY" --json
   npx omnara model-providers create --org <org-id> --name <provider> --api-format openai-responses \
     --base-url https://<resource>.openai.azure.com/openai/v1 --endpoint-path /responses \
     --auth-kind bearer_token --credential-secret-id <sec-id> --json
   npx omnara models create <mpc-id> --org <org-id> --name <model> --provider-model-slug <deployment-name> \
     --context-window-tokens <n> --supports-tools --supports-reasoning --json
   npx omnara grant models add --org <org-id> --project <project-id> --configured-model-id <mdl-id> --json
   ```
2. **MCP secrets, skills and knowledge:** the skill zips have no top folder, so unzip each
   into a folder with the skill's name.
   ```sh
   npx omnara secrets create --org <org-id> --owner-kind project --owner-project-id <project-id> --name <name> --material-kind generic --material-value "$MCP_TOKEN" --json
   unzip <skill>-<version>.zip -d <skill>
   npx omnara skills create --org <org-id> --owner-kind project --owner-project-id <project-id> --archive <skill> --json
   npx omnara memory-stores create --org <org-id> --project <project-id> --name <store> --agent-access read --json
   npx omnara memory-stores files upload <store-id> --org <org-id> --project <project-id> --path <file> --file <local> --json
   ```
3. **Profiles, subagents first:** write each config from the `agent.yaml` example, and
   confirm before updating an existing profile. Always set:
   - `mcp.<server>`: `default_enabled: false` and `permission: { mode: always_ask }`, then
     enable each allowed tool by name, so a tool added to the server later stays off.
   - `delete_after_idle_minutes`, or finished conversations keep their machines and new ones
     fail with a 409 `capacity exceeded`. Files on a deleted machine are lost, and waiting
     for an approval counts as idle, so allow longer than the slowest approval.
   - `tools.delete_machine: { enabled: false }`, since the pool adds that tool.
   - `max_subagents` in total, and `max_instances` for each subagent entry. Neither limits
     how many conversations can run.

   ```sh
   npx omnara profiles create --org <org-id> --project <project-id> --name <name> --file <path> --json
   ```
4. **Callers and function tools:** port the user's code from the `caller.py` example, or in
   TypeScript use `sdk.createAgent`, `sdk.createAgentInput`, `openAgentEventStream` and
   `createCustomToolWorker` from `@omnara/sdk`. Start agents with the profile's ID, not its
   name, and send later messages to `POST /agents/{id}/inputs`. In any language:
   - **Finished** means `idle` with no working subagents or running processes on three polls
     in a row: the agent goes idle between subagent reports.
   - **Then check the newest event.** `stop_reason: error` means the run failed, with no
     text to show for it. After `tool_use` or `max_tokens`, keep polling. Say so if the
     answer is empty, `refusal` or `content_filter`.
   - **Don't act twice.** Send an `Idempotency-Key` when starting or messaging, retry 424, 429
     and 5xx with the same key, and run a function once per tool-call ID.
   - **Authorize** each function call from its `agent_id`, not from an ID the model supplied.
     Show the approver the tool's name and input.
   - **Keep the caller's** checks, prompts and error handling, and ask before adding a
     restriction. Apply its timeout to each stretch of agent work between answers. When it
     runs out, cancel the subagents and then the agent, as `stop` does in the example.
     Canceling only an agent that is waiting for subagents does nothing.
5. **Routines, last:** create them switched off, with an IANA time zone. Tell the user if a
   run can reach an approval or function that nobody will answer.
   ```sh
   npx omnara crons create --org <org-id> --project <project-id> --name <name> \
     --target-type profile --target-agent-profile-id <profile-id> --cron "0 8 * * *" \
     --timezone UTC --message-template "<input>" --no-enabled --json
   ```

## 6. Verify

1. **Setup:** compare the export with `current_config.compiled_definition` from
   `npx omnara profiles get`. Fix each difference or report it. Omnara adds its own
   `skill`, `storage_*`, subagent, process and machine tools.
2. **Run it:** test calls reach the real services, so ask for safe prompts, and get
   approval before allowing any call that changes data. With the ported caller, see each of
   these work once: an MCP call, an approval granted and one
   denied, a skill with its script, a knowledge lookup, a function, a subagent and the
   routine's prompt. Check `npx omnara agents events list <agent-id>` for failed or
   repeated calls, for each subagent too, and that every numbered instruction was followed.
3. **Compare behavior:** if the user agrees, send the same prompts to both agents, more
   than once because answers vary. If Omnara differs every time, look for a lost
   instruction, tool or setting.
4. **Hand over:** share `<web-origin>/projects/<project-id>/agents/<agent-id>`, the created
   resources, the instruction diff, the comparison and the gaps. Don't cut over
   yourself: give the user the steps. Let running conversations finish, switch callers, then
   disable each Foundry routine before enabling its cron, so jobs don't run twice. Leave a
   cron off if its routine was off. To roll back, do the reverse.
