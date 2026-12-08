# AI ABAP Code Review Service

**AI-powered ABAP code review on SAP BTP — fork it, deploy it in an afternoon.**

This service connects Claude (Anthropic's AI) to your SAP system's ADT API and reviews transport requests automatically: ATC findings, naming conventions, dependency analysis, code style.
Review tone, depth, and language are fully customizable by editing Markdown files — no code changes required.
It runs on SAP BTP Cloud Foundry alongside your existing services.
There is no paid service or subscription; you bring your own Anthropic API key and pay Anthropic directly per use (~€0.20 per review with Claude Sonnet, ~€0.10 with Haiku; see [Anthropic pricing](https://www.anthropic.com/pricing)).

<!-- DEMO GIF — see issue #40 -->
*Demo GIF coming soon.*

## Quick start

**Prerequisites:**
- SAP BTP subaccount with Cloud Foundry enabled + a CF user (SAP ID with CF org/space access)
- SAP system with ADT enabled + a technical user with transport read authorizations
  (`SAP_BC_TRANSPORT_ADMINISTRATOR` or equivalent — see [Operations notes](#operations-notes-hf-deployment)
  for known authorization edge cases on S/4HANA)
- Anthropic API key

1. **Update `LICENSE` and `.github/CODEOWNERS`** — replace the Hochfrequenz copyright and team with your own.
   The CI gate (`template-guards.yml`) enforces this and will fail until updated.

2. **Fork and configure** — fill in `config.yml` (`app.name`, `app.module`, `cf.*`, `examples.destination_name`, `examples.sap_client`) and run:

   ```bash
   go run ./cmd/apply-config
   ```

   This rewrites module paths, Go import paths, manifest files, XSUAA security config, CF deploy workflow, and destination-name constants throughout the codebase automatically — you don't touch Go code. See `config.yml` for the full list of configurable fields.

3. **Set repository secrets** — in your GitHub repository go to Settings → Secrets and variables → Actions and add:
   - `ANTHROPIC_API_KEY` — your Anthropic API key
   - `CF_USER` and `CF_PASSWORD` — your Cloud Foundry credentials

   The CD pipeline reads these and sets them on the CF app automatically.

4. **Initial deployment** — copy `vars.example.yml` to `vars.yml`, fill in your CF org/space/domain, then do a one-time manual push to create the CF app and bind services:

   ```bash
   make build-linux   # or: .\scripts\build.ps1 on Windows
   cf push --vars-file vars.yml
   ```

5. **Ongoing updates** — publish a GitHub Release.
   The CD pipeline (`.github/workflows/deploy.yml`) cross-compiles the binary, runs all checks, and pushes to CF automatically using your repository secrets.
   Manual deployment from a developer machine is only needed for the initial setup.

6. **Open** `https://<app-name>-web.<domain>/` and enter a transport request number.

## Customising the review prompts

Beyond the infrastructure setup above, the review behaviour itself is configured entirely in Markdown — no Go code needed.

The five built-in review styles are `review_pedantic.md`, `review_appreciative.md`, `review_analytical.md`, `review_guidelines_hf.md`, and `review_clean_abap.md` — all in `internal/agent/prompts/`.
The file `review_guidelines_hf.md` contains Hochfrequenz-specific coding guidelines — replace it with your own organisation's standards or delete it (and remove its entry from `AllowedPrompts()` in `internal/agent/runner.go`).
The file `review_clean_abap.md` checks against SAP's [Clean ABAP](https://github.com/SAP/styleguides/blob/9e9d325e91e6e682e27d37c8684e412b9e1746f9/clean-abap/CleanABAP_de.md) styleguide; its criteria are a condensed, original-wording summary of that document (© SAP SE and contributors, licensed [CC BY 3.0](https://creativecommons.org/licenses/by/3.0/)).

The shared procedure — which ADT tools to call, in which order, and what format to use — lives in `internal/agent/prompts/review_base.md`.
All styles inherit it. Edit `review_base.md` to change the review language, add/remove ADT tools, or adjust the base instructions.

For the underlying Go + SAP BTP Cloud Foundry template this service is built on,
see [Hochfrequenz/go-sap-btp-cf-template](https://github.com/Hochfrequenz/go-sap-btp-cf-template).

## Architecture

```mermaid
flowchart LR
    Browser([Browser]) --> AR[SAP Approuter\nJWT login]
    AR -->|GET /| Go[Go backend · Gin\nHTMX UI + review API]
    AR -->|POST /api/reviews| Go
    Go -->|tool calls| Agent[Claude Agent\nOpus / Sonnet / Haiku]
    Agent -->|ADT via adtler| DST[Destination Service]
    DST --> CC[Cloud Connector]
    CC -->|HTTPS + Basic Auth| SAP[On-premise SAP\nABAPADT]

    subgraph SAP BTP Cloud Foundry
        AR
        Go
        DST
    end
```

## Why direct ADT wiring, not an MCP server

We considered using [aibap.mcp](https://github.com/Hochfrequenz/aibap.mcp) (also by Hochfrequenz) as the SAP integration layer.
We decided against it because aibap.mcp is a local stdio process: it cannot receive the SOCKS5 proxy configuration that BTP injects at runtime into CF apps, so it has no path through the Cloud Connector to the on-premise SAP system.
Integrating it would mean a second CF app and the same SOCKS5 transport-injection work — with no meaningful gain for the read-only scope we need.

Direct wiring via [adtler](https://github.com/Hochfrequenz/adtler) (the Go ADT client library) keeps everything in a single CF app with BTP auth fully wired.
See [issue #7](https://github.com/Hochfrequenz/ai-abap-code-review-service/issues/7) for the full analysis; revisit if the SAP system moves to the cloud or write operations become in scope.

## Local development

**The server cannot run locally without BTP.**
`cmd/server/main.go` calls `btpingo.LoadEnv()` (from [github.com/hochfrequenz/btpingo](https://github.com/hochfrequenz/btpingo)) on startup, which reads `VCAP_SERVICES` and `VCAP_APPLICATION` — CF-injected environment variables that are absent on a developer laptop.
If they are missing the server refuses to start.
This is intentional: there is no meaningful stub mode for the three-leg BTP dance (XSUAA → Destination → Cloud Connector).

Unit tests (`go test ./...`) run without any BTP or SAP credentials — they use fakes throughout.

For integration tests against a real SAP system see [issue #6](https://github.com/Hochfrequenz/ai-abap-code-review-service/issues/6) — the `internal/agent/` tests can connect directly to SAP without the Cloud Connector, so only `SAP_INTEGRATION_*` env vars are needed, not a full BTP stack.

## How it works

1. **Submit** — the user enters a transport request ID (e.g. `DEVK900123`) at `GET /`.
2. **Create job** — `POST /api/reviews` validates the TR ID, creates an async review job, and returns a link to `GET /reviews/:id`.
3. **Agent runs** — a Claude tool-use loop (`internal/agent/runner.go`) autonomously decides which ADT tools to call. Available tools include `list_tr_objects`, `fetch_source`, `fetch_class_includes`, `syntax_check`, `run_atc_check`, `get_object_info`, `diff_active_inactive`, `where_used`, and `get_version_history`. The review prompt (`internal/agent/prompts/review_base.md`) guides which tools to call and in what order.
4. **Review ready** — the agent writes a structured markdown review.
   `GET /reviews/:id` polls every 3 s until the job is done, then renders printable HTML via goldmark.

ADT calls travel through the BTP Connectivity SOCKS5 proxy to the on-premise SAP system using the destination configured in `config.yml`.

## Deployed instance (Hochfrequenz)

| | URL |
|---|---|
| **Web UI** (XSUAA login required) | [ai-abap-code-review-service-web.cfapps.eu10.hana.ondemand.com](https://ai-abap-code-review-service-web.cfapps.eu10.hana.ondemand.com/) — on the login page, choose **Default Identity Provider** |
| Health | [/healthz](https://ai-abap-code-review-service.cfapps.eu10.hana.ondemand.com/healthz) |
| Version | [/version](https://ai-abap-code-review-service.cfapps.eu10.hana.ondemand.com/version) |

CI/CD: deployment is triggered by [publishing a new GitHub Release](https://github.com/Hochfrequenz/ai-abap-code-review-service/releases/new) — not by push to `main`.
The workflow ([`.github/workflows/deploy.yml`](.github/workflows/deploy.yml)) cross-compiles the binary, runs the full gate (test + lint + fmt), pushes to the `dev` CF space on `eu10`, and smoke-tests `/healthz` and `/version`.

> [!WARNING]
> As of 2026-06-22 the re-deployment and any restart of the application truncate existing reviews.
> This is because there is no persistence layer yet:
> All review results live in RAM only and are lost when the server application restarts.

## Operations notes (HF deployment)

The following findings are specific to the Hochfrequenz deployment and are kept here as a reference for the original operators and for forks that encounter similar environments.
Your system may behave differently.

### Finding the SAP technical user

The BTP Destination `HF_S4` authenticates to the on-premise SAP system with a technical username and password (BasicAuthentication).
To see which user that is:

> BTP cockpit → **Connectivity → Destinations → HF_S4** → Authentication section → **User** field

The technical user should have `SAP_BC_TRANSPORT_ADMINISTRATOR` in SAP (SU01 → Roles tab) for general CTS access via ADT.
However, adding this role alone does **not** fix the empty TR list — see the KORRDEV note below for the real root cause.

### XSUAA login: choose Default Identity Provider

The login page shows multiple identity providers.
Always choose **Default Identity Provider** (SAP ID Service / accounts.sap.com).
Corporate SSO is listed separately and will not work for this app.

### Transport request suggestions: why SQL instead of the ADT organizer tree

The standard ADT endpoint for listing open TRs (`GET /sap/bc/adt/cts/transportrequests` with Accept `application/vnd.sap.adt.transportorganizertree.v1+xml`) returns an empty `<tm:root/>` on this S/4HANA system.
Root cause: the system classifies its transport requests as `KORRDEV="SYST"` or `"CUST"` instead of the standard `"K"` (workbench).
The organizer tree endpoint silently ignores non-K requests.

Workaround implemented in `internal/adtclient/sqllister.go`: query `E070` and `E07T` directly via `RunQuery` (ADT data preview SQL API).
This returns all request types regardless of KORRDEV.
See [adtler issue #63](https://github.com/Hochfrequenz/adtler/issues/63) for the full root cause analysis.

### `/healthz` returns 503 when `ANTHROPIC_API_KEY` is missing

The health endpoint checks for required env vars at runtime.
If the key is missing it returns `503 {"error":{"code":"internal","message":"server misconfigured: missing required environment variables: ANTHROPIC_API_KEY"}}` — this is intentional.
Set the key via `cf set-env <your-app-name> ANTHROPIC_API_KEY sk-ant-...` then `cf restage`.

### `/readyz`: is the SAP connection working?

`GET /readyz` (unauthenticated, like `/healthz`) checks the whole on-premise chain — Destination service, Connectivity proxy, Cloud Connector, the ADT node and the technical user's logon — with one ADT data-preview query (`SELECT TRKORR FROM E070`, one row), the same kind of call the transport list makes.
It goes through the same adtler client and SAP session as the reviews, so while that session is alive it checks the session rather than the password: a password changed in SAP shows up in `/readyz` once the session has ended.
It answers `200 {"status":"ok","upstream":"ok"}` or `503 {"status":"degraded","upstream":"unreachable"}`, never any error detail; the cause is in the app log (`readiness probe failed`, at ERROR, at most once per 30 s per instance while SAP is unreachable — keep that in mind for alerts keyed on ERROR).
The result is cached for 30 s, so anonymous callers cause at most one probe per 30 s per app instance (one ADT request, or up to three when the CSRF token or session has to be renewed); it does not open a new SAP session on every run.
Right after the breaker closes, `/readyz` can still answer 503 for up to 30 s if a review call took the breaker's probe slot first; it heals on its own.
Do not point the CF health check (`health-check-type` in `manifest.yml`, today the default port check) at `/readyz`: a health check that depends on SAP would turn a Cloud Connector outage into app restarts.

### Wrong SAP password: the logon breaker

The destination authenticates with Basic auth, and SAP locks the technical user after `login/fails_to_user_lock` failed logons (SAP default: 5).
Every ADT request goes through a logon breaker ([`btpingo.LogonBreaker`](https://pkg.go.dev/github.com/hochfrequenz/btpingo#LogonBreaker)): after SAP rejects the logon once (HTTP 401), the app stops sending the password.
New reviews then fail at the start with "ADT nicht erreichbar", a review already running gets the refusals as failed tool calls, the transport list stays empty and `/readyz` answers 503.
Every 15 minutes one call is let through as a probe (a review, the transport list or `/readyz`, whichever comes first); if SAP rejects that one too, the breaker stays shut until the app restarts.
The app log shows `on-premise logon rejected, logon breaker open` at ERROR.

What to do:

- **Wrong password in the destination** (for example after a password change in SAP): correct it in the destination, then `cf restart` the app. The destination is read once at startup, so nothing else picks up the new password.
- **Technical user locked in SAP** with the destination still correct: unlock it in SAP (SU01). The next probe closes the breaker; if the breaker has already shut for good, `cf restart` the app.

Each app instance and each start has its own budget: from startup, a wrong password costs up to two failed logons before the breaker shuts (up to four if something between BTP and SAP strips SAP's `WWW-Authenticate` challenge).
If the password goes bad while reviews are running, every call already in flight fails on its own, so the cost there is the number of concurrent calls plus one.
So fix the cause before restarting, and restart once.

### JWT `user_name` is an email, not a SAP username

The XSUAA JWT claim `user_name` contains the user's BTP email address (e.g. `user@example.com`).
SAP CTS stores usernames as short login IDs (e.g. `JDOE`).
These cannot be mapped automatically — do not use `user_name` as a SAP user filter.

## Customisation

| What | Where |
| ---- | ----- |
| Review style | Select in the UI; edit `internal/agent/prompts/review_*.md` for tone/criteria/format |
| Shared review procedure | `internal/agent/prompts/review_base.md` (tool-calling steps, ATC rule, code-block format) |
| AI model | Select per review in the UI; models defined in `AllowedModels()` in `internal/agent/runner.go` |
| Token budget | `reviewMaxTokens` constant in `internal/agent/runner.go` |
| Persistence (swap in-memory store) | implement `reviewstore.JobStore` in `internal/reviewstore/store.go` |

## License

MIT, see [LICENSE](LICENSE).
