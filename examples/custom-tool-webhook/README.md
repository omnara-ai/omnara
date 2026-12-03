# Custom tools over signed webhooks

[![Deploy to Cloudflare](https://deploy.workers.cloudflare.com/button)](https://deploy.workers.cloudflare.com/?url=https://github.com/omnara-ai/omnara/tree/main/examples/custom-tool-webhook)
[![Deploy with Vercel](https://vercel.com/button)](https://vercel.com/new/clone?repository-url=https%3A%2F%2Fgithub.com%2Fomnara-ai%2Fomnara%2Ftree%2Fmain%2Fexamples%2Fcustom-tool-webhook&project-name=omnara-custom-tool-webhook&repository-name=omnara-custom-tool-webhook&env=OMNARA_API_KEY,OMNARA_ORG_ID,OMNARA_PROJECT_ID,WEBHOOK_SIGNING_SECRET&envDescription=Your%20Omnara%20personal%20access%20token%2C%20organization%20and%20project%20IDs%2C%20and%20the%20base64%20webhook%20signing%20secret.&envLink=https%3A%2F%2Fgithub.com%2Fomnara-ai%2Fomnara%2Ftree%2Fmain%2Fexamples%2Fcustom-tool-webhook%23deploy)

A small TypeScript receiver runs a `text_length` custom tool with the SDK's
`createCustomToolWorker` and posts the result back to Omnara. Each webhook is
handled before it is acknowledged, so Omnara's own webhook retries recover
anything that fails. The receiver verifies Standard Webhooks signatures before
parsing the payload and subscribes only to `tool_call_update`.

The same app runs on Cloudflare Workers ([worker.ts](worker.ts)), Vercel
([api/webhook.ts](api/webhook.ts)), or as a local Node server
([server.ts](server.ts)). The tool and webhook handling live in [app.ts](app.ts).

## Deploy

1. Generate a signing key with `openssl rand -base64 32`. Save it as a
   project-accessible **generic secret** in Omnara and keep the same value for
   the receiver. Keep this secret out of agent machines and tool inputs; anyone
   holding it can sign requests to your tool handlers.
2. Deploy the receiver with one of the buttons above, or run it locally (below).
   It needs these environment variables:

   | Variable | Value |
   | --- | --- |
   | `OMNARA_API_KEY` | A personal access token (`omnara_pat_v1_...`) |
   | `OMNARA_ORG_ID` | The organization ID (`org_...`) |
   | `OMNARA_PROJECT_ID` | The project ID (`proj_...`) |
   | `WEBHOOK_SIGNING_SECRET` | The base64 value from step 1, not the secret's `sec_...` ID |
   | `OMNARA_AGENT_PROFILE_ID` | Optional: run only calls from agents launched from this profile |
   | `OMNARA_API_URL` | Optional: overrides `https://api.omnara.com/v1` |

   The webhook URL depends on where it runs:

   | Where | Webhook URL |
   | --- | --- |
   | Cloudflare Workers | `https://<worker>.<subdomain>.workers.dev/webhook` |
   | Vercel | `https://<project>.vercel.app/api/webhook` |
   | Local, through an HTTPS tunnel | `https://<tunnel>/webhook` |

3. In the Omnara dashboard, create a profile using `agent.yaml`. The config
   uses `omnara-openrouter` / `openai/gpt-6.2-sol`; choose another model if
   that one isn't available to your project. Open the project's **Webhooks**
   tab and add the webhook URL. Under **Receive events from**, choose **Agents
   using one profile**, then select that profile in **Agent profile**. Select
   **Tool-call updates** and choose the signing secret.
4. Launch the profile and send: **Count the characters in "hello 🌍".**
   The tool returns 7 Unicode code points.

### Run locally

Requires Node 22+ and pnpm:

```sh
cd examples/custom-tool-webhook
pnpm install --frozen-lockfile
cp .env.example .env
```

Fill in `.env`, run `pnpm start`, and expose `http://127.0.0.1:3000` through an
HTTPS tunnel. `PORT` optionally overrides 3000.

## Delivery and recovery

The receiver runs the tool and submits its result before answering the
webhook:

- **Success:** it returns `204`, and Omnara stops delivering that notification.
- **A failure Omnara can retry**, such as a result submission that fails or a
  process that dies mid-request: it returns `500`, or nothing at all. Omnara
  allows each delivery five seconds and redelivers with backoff for up to ten
  minutes. A redelivery computes the result again. Omnara keeps the first
  result for a call and answers later ones with `409
  tool_call_already_completed`, which the SDK treats as done.
- **A permanent rejection** of the result (HTTP 400, 413 or 422): it logs the
  error and returns `204`, because computing the same result again can't fix
  it. Correct the result, or submit an explicit failed result.

This works because `text_length` finishes in milliseconds and gives the same
answer every time. Adapt it before using it for other tools:

- **Slow tools** won't fit in five seconds. Save the verified event to a job
  queue, acknowledge it, and submit the result when the job finishes. Return
  `{ outcome: 'deferred' }` from the handler so the SDK submits nothing itself.
- **Tools with side effects**, such as sending an email, must not repeat the
  action on a redelivery. Make the action idempotent by tool-call ID and keep
  any result you need in your own durable storage.
- **Calls that never get a result**, because every delivery failed for ten
  minutes, keep the agent waiting. Once custom-tool `timeout_seconds` ships
  ([omnara-ai/omnara#781](https://github.com/omnara-ai/omnara/pull/781)), set
  it on the tool so the call fails after that long and the agent continues.

See the [custom-tool guide](https://docs.omnara.com/tools/custom#typescript-helper)
for deferred jobs, cancellation, and recovery checks, and the
[webhook guide](https://docs.omnara.com/events/webhooks) for delivery and
retry rules.

## Check

```sh
pnpm test
pnpm run typecheck
```
