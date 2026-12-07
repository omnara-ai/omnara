# Custom tools over signed webhooks

[![Deploy to Cloudflare](https://deploy.workers.cloudflare.com/button)](https://deploy.workers.cloudflare.com/?url=https://github.com/omnara-ai/omnara/tree/main/examples/custom-tool-webhook)
[![Deploy with Vercel](https://vercel.com/button)](https://vercel.com/new/clone?repository-url=https%3A%2F%2Fgithub.com%2Fomnara-ai%2Fomnara%2Ftree%2Fmain%2Fexamples%2Fcustom-tool-webhook&project-name=omnara-custom-tool-webhook&repository-name=omnara-custom-tool-webhook&env=OMNARA_API_KEY,OMNARA_ORG_ID,OMNARA_PROJECT_ID,WEBHOOK_SIGNING_SECRET&envDescription=Your%20Omnara%20personal%20access%20token%2C%20organization%20and%20project%20IDs%2C%20and%20the%20base64%20webhook%20signing%20secret.&envLink=https%3A%2F%2Fgithub.com%2Fomnara-ai%2Fomnara%2Ftree%2Fmain%2Fexamples%2Fcustom-tool-webhook%23deploy)

A TypeScript webhook receiver for Omnara [custom tools](https://docs.omnara.com/tools/custom). It verifies Standard Webhooks signatures, executes a `text_length` tool with `createCustomToolWorker`, and submits the result inline before returning `204`.

The same Hono app in [app.ts](app.ts) runs on Cloudflare Workers, Vercel, and locally via [server.ts](server.ts)—all serving `POST /webhook`.

## Deploy

1. **Create a signing secret.** Run `openssl rand -base64 32` and save the value as a project-accessible **generic secret** in Omnara. Keep it out of agent machines and tool inputs.
2. **Deploy the receiver** with one of the buttons above (or run locally below) using these environment variables:

   | Variable | Description |
   | --- | --- |
   | `OMNARA_API_KEY` | Personal access token (`omnara_pat_v1_...`) |
   | `OMNARA_ORG_ID` | Organization ID (`org_...`) |
   | `OMNARA_PROJECT_ID` | Project ID (`proj_...`) |
   | `WEBHOOK_SIGNING_SECRET` | Base64 signing secret from step 1 (not the `sec_...` ID) |
   | `OMNARA_AGENT_PROFILE_ID` | Optional: handle calls only from this agent profile |
   | `OMNARA_API_URL` | Optional: defaults to `https://api.omnara.com/v1` |

3. **Configure Omnara.** Create an agent profile from [agent.yaml](agent.yaml) (change the model if `omnara-openrouter` / `openai/gpt-6.2-sol` isn't granted to your project). In the project's **Webhooks** tab, add `https://<your-host>/webhook`, filter to that profile, subscribe to **Tool-call updates**, and select your signing secret.
4. **Test it.** Launch the profile and send `Count the characters in "hello 🌍".` — the tool returns `7`.

## Run locally

Requires Node 22+ and pnpm:

```sh
cd examples/custom-tool-webhook
pnpm install --frozen-lockfile
cp .env.example .env   # fill in your values (optional: PORT=3000)
pnpm start
```

Expose `http://127.0.0.1:3000/webhook` over HTTPS (for example with `cloudflared` or `ngrok`).

Run tests and type-checking:

```sh
pnpm test
pnpm run typecheck
```

## How delivery works

Each webhook runs the tool and submits its result before replying:

- **Success (`204`)**: Result submitted; Omnara stops retrying.
- **Transient failure (`500` or timeout)**: Omnara times out deliveries after 5 seconds and redelivers with backoff for up to 10 minutes. Duplicate submissions return `409`, which the SDK treats as completed.
- **Permanent rejection (`400`, `413`, `422`)**: Logged and acknowledged with `204` since retrying the same payload won't help.

Redelivery stops after 10 minutes, so the receiver also runs a [recovery check](https://docs.omnara.com/tools/custom#schedule-finite-recovery-checks) that lists calls still `ready` and runs them:

- **Locally** (`pnpm start`): at startup and every minute.
- **Cloudflare**: every minute from a Cron Trigger in [wrangler.jsonc](wrangler.jsonc), and after a webhook if a minute has passed since the last check.
- **Vercel**: after a webhook if a minute has passed since the last check, in the background with `waitUntil`. Hobby plans can't schedule a cron more than once a day, so a call that is still `ready` when traffic stops waits for the next webhook.

Inline handling works because `text_length` is fast and repeatable. For slow or side-effecting tools, enqueue durable jobs with idempotency keys instead—see the [custom-tool](https://docs.omnara.com/tools/custom#typescript-helper) and [webhook](https://docs.omnara.com/events/webhooks) guides.
