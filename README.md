# pr-explainer

A prototype "explain this PR" GitHub App. On each PR push it:

1. waits until pushes stop. Each push starts a run; a run whose head is no longer current exits as `superseded`;
2. reuses the last explanation if the diff hasn't changed (for example, a rebase);
3. downloads the head and merge-base trees and uploads them to a **Render Sandbox with no network**;
4. runs **Claude Opus 5.5** with read-only tools (`read_file`, `grep`, `list_dir` in the sandbox; `get_issue` via GitHub) to write a structured explanation. Every claim cites exact lines;
5. **checks it**: code drops citations to missing or out-of-range lines and fills in file coverage. Then **Claude Sonnet 5.5** checks each claim against its cited lines, Opus fixes what was flagged, and Sonnet checks again. Claims that still fail are removed;
6. posts or updates **one** PR comment. A hidden marker in the comment stores the head SHA and diff hash, so no database is needed.

It explains; it doesn't review, score or approve.

```
GitHub ──webhook──▶ cmd/webhook (web service) ──RunTask──▶ cmd/workflow (Render Workflow: explainPR)
                         │ marks comment "updating"              │
                         ▼                                        ├─ GitHub API (token stays here)
                       GitHub                                     ├─ Claude API
                                                                  └─ Render Sandbox (deny-all; repo files only)
```

Secrets never enter the sandbox. Repository content, including any prompt injection, can only reach the model, and the model can only call read-only tools.

## Layout

| Path | What |
|---|---|
| `cmd/webhook` | Checks the signature, starts the task with idempotency key `repo#pr@sha`, marks the comment as updating |
| `cmd/workflow` | Registers the `explainPR(repo, number, sha, installationID)` task |
| `cmd/explain-local` | Runs the whole pipeline on one PR from your terminal |
| `internal/pipeline` | The six steps above |
| `internal/agent` | Tool loop, critic, revise; prompts in `internal/agent/prompts/` |
| `internal/verify` | Citation and coverage checks |
| `internal/diff` | Diff parser, `H12 +` / `B40 -` line annotation, noise filter, change hash |
| `internal/sandbox` | Render Sandbox create/upload/exec/terminate |
| `internal/gh` | GitHub App auth, PR data, tarballs, comment upsert |
| `internal/render` | Explanation → markdown |

## Setup

### 1. Create a GitHub App
GitHub → Settings → Developer settings → GitHub Apps → New.
- **Webhook URL**: `https://<webhook-service>.onrender.com/webhook`. Fill this in after step 4; until then, uncheck "Active".
- **Webhook secret**: a random string, e.g. `openssl rand -hex 32`.
- **Repository permissions**: Contents *Read*, Pull requests *Read & write*, Issues *Read*, Metadata *Read*.
- **Subscribe to events**: Pull request.
- Generate a private key (.pem). Install the App on a test repository.

### 2. Configure
`cp .env.example .env` and fill it in. `RENDER_API_KEY` is a Render API key; `RENDER_WORKSPACE_ID` is the workspace that owns the sandboxes and the workflow.

### 3. Try it locally
```sh
set -a; . ./.env; set +a
go test ./internal/...
go test -tags integration ./internal/sandbox/ -run TestSmoke -v   # one real sandbox, terminated at the end
go run ./cmd/explain-local owner/repo#123                         # prints the comment
go run ./cmd/explain-local --post owner/repo#123                  # posts it
```
Locally, the workflow can run under the dev server:
```sh
go build -o bin/workflow ./cmd/workflow
render workflows dev -- ./bin/workflow
render workflows start explainPR --local --input='["owner/repo", 123, "<head sha>", <installation id>]'
```

### 4. Deploy to Render
Push this directory to a GitHub repo first. Render deploys from git. Go workflows can't be in a Blueprint yet, so use the CLI:
```sh
render workflows create --name pr-explainer --runtime go --repo <git-url> --branch main \
  --build-command "go build -o bin/workflow ./cmd/workflow" --run-command "./bin/workflow" \
  --env-file .env --confirm

render services create --type web_service --name pr-explainer-webhook --runtime go \
  --repo <git-url> --branch main --plan starter \
  --build-command "go build -o bin/webhook ./cmd/webhook" --start-command "./bin/webhook" \
  --health-check-path /healthz \
  --secret-file github-app.pem:./path/to/app.pem \
  --env-var GITHUB_APP_PRIVATE_KEY_PATH=/etc/secrets/github-app.pem \
  --env-var GITHUB_APP_ID=... --env-var GITHUB_WEBHOOK_SECRET=... \
  --env-var RENDER_API_KEY=... --env-var RENDER_WORKSPACE_ID=... --env-var WORKFLOW_SLUG=pr-explainer --confirm
```
In `.env`, for the workflow, put the PEM on one line with literal `\n` between lines. Then put the service URL plus `/webhook` in the GitHub App and activate it.

## Knobs
`FIRST_DEBOUNCE_SECONDS` (default 0: a PR with no explanation yet is explained right away), `DEBOUNCE_SECONDS` (default 300: the wait after later pushes), `WRITER_MODEL` (default `claude-opus-5-5`), `CRITIC_MODEL` (default `claude-sonnet-5-5`). 

**LLM gateway.** Set `LLM_GATEWAY_BASE_URL` (e.g. `https://llm-gateway.example.com/v1`), `LLM_GATEWAY_API_KEY` and, if needed, `LLM_GATEWAY_PROXY` (an HTTP proxy, e.g. `http://proxy.internal:8080`) to send model requests through a gateway such as [gollm](https://github.com/amalgamated-tools/gollm) instead of the Anthropic API. The gateway must serve the Anthropic Messages API and OpenAI-compatible APIs. Defaults become `claude-opus-5.5` and `claude-sonnet-5.5`. Gateways may reject the server-side `fallbacks` field, so it's left out, and the comment shows no dollar cost because the gateway's billing may not be per token. Claude models use the Anthropic-compatible `/v1/messages`; any other model in the gateway's catalog (`/v1/models`) goes through the OpenAI-compatible endpoint the catalog lists for it: `/v1/responses` (GPT-5/6, Grok, MAI-code) or `/v1/chat/completions` (Gemini, GPT-4.x), e.g. `WRITER_MODEL=gpt-6.3-astra`. If the gateway is only reachable on a private network, run the workflow in the same region as the proxy (sandboxes stay in Oregon, the only sandbox region).

Bump `agent.PromptVersion` after changing prompts; that changes the diff hash, so old PRs get re-explained.

**OpenTelemetry.** Set `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` and/or `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` (full URLs, OTLP over HTTP), or `OTEL_EXPORTER_OTLP_ENDPOINT` for both, to export metrics and logs from the webhook and the workflow. Logs always go to stderr as well, which Render shows in its log viewer. Nothing is exported when no endpoint is set; `OTEL_SDK_DISABLED=true` or `OTEL_{METRICS,LOGS}_EXPORTER=none` turns export off. Other standard variables (`OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES`, `OTEL_EXPORTER_OTLP_HEADERS`, timeouts) work as usual; the default service names are `pr-explainer-workflow` and `pr-explainer-webhook`. The workflow flushes at the end of every task run. Metrics, all labeled by `repo`:

| Metric | Labels |
|---|---|
| `prexplainer.runs`, `prexplainer.run.duration` (s) | `status`: posted, printed, reused, superseded, skipped, failed |
| `prexplainer.step.duration` (s) | `step`: wait, download, sandbox, write, critic, revise, critic_recheck, post |
| `prexplainer.claims` | `outcome`: checked, flagged, corrected, removed |
| `prexplainer.cost` (USD estimate), `prexplainer.tokens`, `prexplainer.tool_calls` | `tokens` also has `model` and `type` |
| `prexplainer.webhook.events` | `action`, `outcome`: started, start_failed, bot, closed, ignored |

## Known limits
- The Go workflow SDK has no durable sleep, so the wait is a plain sleep inside the task (up to 5 minutes of task compute per push).
- Before every step (and at most every 20 s inside the model loops) a run re-reads the PR and stops if it was closed, merged or pushed to again. On close the webhook service also clears the "updating" banner. Bot-authored PRs are dropped by the webhook service before a task starts.
- GitHub won't return diffs for very large PRs (over about 300 files or 20k lines); those runs fail with an error note in the comment.
- Repos over 300 MB are refused. Each run downloads two tarballs.
- Linked issues come from the PR body (`Fixes #N`, `#N`, issue URLs), not GitHub's linked-issue sidebar.
- No per-account usage limits or billing; the comment footer shows each run's estimated cost.
