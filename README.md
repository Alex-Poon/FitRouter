# FitRouter

**One endpoint. Every model. Always the right one.**

A self-hosted, drop-in proxy for Anthropic, OpenAI, and Gemini that picks the
best model for *every* request using a tiny on-box embedder — not a vibes-based
prompt — and rides your own Claude/Codex subscription until it actually runs out.

[![Go](https://img.shields.io/badge/Go-1.25%2B-00ADD8?logo=go)](go.mod)
[![License: ELv2](https://img.shields.io/badge/License-ELv2-00BFB3.svg)](https://www.elastic.co/licensing/elastic-license)

> **FitRouter is a fork of [Weave's open-source router](https://github.com/workweave/router)**
> (which ranks #1 on the [RouterArena leaderboard](https://github.com/RouteWorks/RouterArena) [^2]),
> maintained for self-hosted use and licensed under the Elastic License 2.0.
> All upstream routing credit belongs to Weave; see [Credits](#credits).
>
> This fork adds **subscription usage-limit awareness** — see
> [Subscription usage limits](#subscription-usage-limits).

---

## What it does

Point Claude Code, Codex, Cursor, or your own app at `localhost:8080`. FitRouter:

- 🎯 **Routes per request.** A cluster scorer derived from
  [Avengers-Pro](https://arxiv.org/abs/2508.12631) [^1] picks the right
  model from your enabled providers, every turn.
- 🔌 **Speaks everyone's API.** Anthropic Messages, OpenAI Chat Completions,
  Gemini native. Streaming, tools, vision, the works.
- 🧠 **Knows OSS too.** DeepSeek, Kimi, GLM, Qwen, Llama, Mistral via
  OpenRouter (or any OpenAI-compatible endpoint).
- 🔒 **BYOK by default.** Provider keys stay on your box, encrypted at rest.
- 💳 **Subscription-aware.** Rides your own Claude/Codex plan while it has
  headroom, then routes (or fails over) only as the limit nears — see below.
- 📊 **Observable.** OTLP traces out of the box. Use the built-in dashboard
  (<http://localhost:8080/ui/dashboard>) or drop in Honeycomb, Datadog, Grafana.

## Self-host quickstart

FitRouter runs entirely on your own box — no external account, no per-request
fee. In `selfhosted` mode (the default) there is no credit ledger and no
metering: you pay your upstream providers directly, or use your own
subscription.

```bash
# 1. Drop a provider key in. OpenRouter is the recommended baseline.
echo "OPENROUTER_API_KEY=sk-or-v1-..." >> .env.local

# 2. Boot Postgres + router on :8080 and seed an rk_ key.
make full-setup
```

The router is up at <http://localhost:8080>, the dashboard at
<http://localhost:8080/ui/> (password: `admin` — **change it** for any
internet-facing deploy via `ROUTER_ADMIN_PASSWORD`), and your `rk_...` key
prints in the logs.

```bash
# Call it like Anthropic
curl -sS http://localhost:8080/v1/messages \
  -H "Authorization: Bearer rk_..." \
  -d '{"model":"claude-sonnet-4-5","max_tokens":256,
       "messages":[{"role":"user","content":"hi"}]}'

# ...or like OpenAI
curl -sS http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer rk_..." \
  -d '{"model":"gpt-4o-mini",
       "messages":[{"role":"user","content":"hi"}]}'

# Peek at the routing decision without proxying
curl -sS http://localhost:8080/v1/route -H "Authorization: Bearer rk_..." -d '...'
```

> Two keys, don't mix them up:
> - `sk-or-...` / `sk-ant-...` / `sk-...` = your **upstream** provider key. Lives in `.env.local`.
> - `rk_...` = your **router** key. Clients send this as a Bearer token.

## Subscription usage limits

FitRouter is built to lean on the Claude/Codex plan you already pay for, and to
get out of its own way as that plan approaches its rate limit. A subscription
(Pro/Max) isn't unlimited — Anthropic enforces a rolling 5-hour and a weekly
quota window (the same data `claude /usage` reports) and returns a **429** when
you hit it. FitRouter observes that headroom from every upstream response and
adjusts behavior across three layers:

**1. Subscription-aware routing** *(on by default)* — discounts a covered
model's routing *cost* in proportion to your remaining subscription headroom, so
the scorer prefers serving on your plan while it has slack and backs off only as
the window binds:

```text
factor(u) = ε + (1 − ε)·u^γ      # u = observed utilization (0..1)
```

| Env var | Default | Purpose |
| --- | --- | --- |
| `ROUTER_SUBSCRIPTION_AWARE_ROUTING` | `true` | Master switch for the cost discount. |
| `ROUTER_SUBSCRIPTION_COST_EPSILON` | `0.05` | Floor multiplier when the window is fully slack. |
| `ROUTER_SUBSCRIPTION_COST_GAMMA` | `2` | Curvature — higher stays near ε until near the cap. |
| `ROUTER_SUBSCRIPTION_OBSERVATION_TTL` | `10m` | Min freshness floor for an observed reading. |

**2. Usage-bypass gate** *(self-hosted opt-in)* — while subscription
utilization is **below** the threshold, an Anthropic-model turn is served
straight to your subscription (no routing, no model substitution, no debit),
keeping the prompt cache warm; once utilization crosses it, normal routing takes
over so you conserve the remainder:

```bash
ROUTER_USAGE_BYPASS_THRESHOLD=0.9   # bypass while util < 90%; unset = off
```

Self-hosted only: managed deployments drive this per-installation from a control
plane, and a deployment-wide default would bypass billing for tenants that never
opted in. A per-installation setting always takes precedence.

**3. Subscription-exhaustion failover** *(opt-in)* — when your subscription is
rate-limited (429), retry the **same model** on a paid credential
(`ANTHROPIC_API_KEY` or a BYOK key) instead of surfacing the 429, so you keep
working instead of waiting out the reset window:

```bash
ROUTER_SUBSCRIPTION_EXHAUSTION_FAILOVER=true   # default off
```

Off by default because the retry spends money on the paid key (in `selfhosted`
mode that's whatever your provider bills — FitRouter never charges you). It is a
no-op unless a paid credential is actually configured for the provider;
otherwise the 429 surfaces unchanged.

Each retry/decision is stamped on the OTel span
(`dispatch.subscription_exhaustion_failover`, `cost.subscription_served`) so the
behavior is auditable.

## Wire it into your tools

The installer under [`install/`](install/README.md) wires editors/CLIs to a
router base URL — point it at your self-hosted instance with `--base-url`.

- **Claude Code.** `make install-cc` wires Claude Code to the local
  self-hosted router (also run automatically at the end of `make full-setup`).
  Slash commands `/router-off`, `/router-on`, `/router-status` toggle it.
- **Codex** (OpenAI CLI). The installer patches `~/.codex/config.toml` with a
  managed provider block and sets `model_provider`. Re-install/uninstall rewrite
  only the managed block.
- **opencode.** The installer merges a managed provider entry into
  `opencode.json`, pointed at the router's `/v1` endpoint (spoken as the
  Anthropic Messages API natively).
- **Cursor** *(early beta).* Settings → Models → *Override OpenAI Base URL* →
  `http://localhost:8080/v1`, paste `rk_...` as the API key.

> **Note on functional identifiers.** The router key header
> (`X-Weave-Router-Key`), the `weave` provider block in editor configs, the
> `rk_` key prefix, and the `/ui/*` admin surface keep their upstream names —
> they are emitted by the binary and installer this fork is built on, so
> renaming them in docs only would break them. The product is FitRouter; the
> wire-level identifiers are inherited from upstream.

## Endpoints

| Endpoint                       | Format                                   |
| ------------------------------ | ---------------------------------------- |
| `POST /v1/messages`            | Anthropic Messages, routed               |
| `POST /v1/chat/completions`    | OpenAI Chat Completions, routed          |
| `POST /v1beta/models/:action`  | Gemini `generateContent`, routed         |
| `POST /v1/route`               | Returns the decision, no upstream call   |
| `GET /v1/models` &nbsp;·&nbsp; `POST /v1/messages/count_tokens` | Anthropic passthrough |
| `GET /health` &nbsp;·&nbsp; `GET /validate` | liveness + key check         |

## Deeper docs

- 📐 [**Configuration reference**](docs/CONFIGURATION.md): every env var,
  BYOK encryption, OTel knobs, cluster routing, deployment modes.
- 🛠️ [**Contributing**](CONTRIBUTING.md): layering rules, hot-reload dev,
  migrations, tests, the whole engineering loop.
- 🏗️ [**Architecture**](AGENTS.md): package layout, import contracts,
  recipes for adding endpoints / providers / strategies.

## Credits

FitRouter is a fork of the open-source router by
[Weave](https://www.workweave.ai); the routing engine, cluster scorer, and the
bulk of this codebase are their work. The per-request routing approach is
derived from [Avengers-Pro](https://arxiv.org/abs/2508.12631) [^1], and the
upstream router ranks #1 on [RouterArena](https://github.com/RouteWorks/RouterArena) [^2].
This fork adds the subscription usage-limit features documented above and is
distributed under the same [Elastic License 2.0](https://www.elastic.co/licensing/elastic-license);
see [`LICENSE`](LICENSE).

---

[^1]: Zhang, Y. et al. *Beyond GPT-5: Making LLMs Cheaper and Better via
    Performance–Efficiency Optimized Routing* (Avengers-Pro).
    arXiv:2508.12631, 2025. <https://arxiv.org/abs/2508.12631>

[^2]: Lu, Y., Liu, R., Yuan, J., Cui, X., Zhang, S., Liu, H., & Xing, J.
    *RouterArena: An Open Platform for Comprehensive Comparison of LLM
    Routers.* arXiv:2510.00202, 2025. <https://arxiv.org/abs/2510.00202>
