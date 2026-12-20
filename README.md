# LLM Router — Sub-Millisecond, Cost- & Taint-Aware LLM Gateway in Go

[![License](https://img.shields.io/badge/license-Apache_2.0-10b981)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.24+-00add8)](go.mod)
[![Throughput](https://img.shields.io/badge/throughput-15%2C075_RPS-10b981)](#verified-benchmarks)
[![Scorer](https://img.shields.io/badge/scorer-713ns%2Fop-0ea5e9)](#verified-benchmarks)
[![Cost Savings](https://img.shields.io/badge/verified_savings-37.5%25-10b981)](#verified-benchmarks)
[![Direct Deps](https://img.shields.io/badge/direct_deps-2-38bdf8)](go.mod)

**Cut LLM inference spend by `37.5%` without breaking prompt KV-caches or leaking sensitive prompts to public clouds — in a single OpenAI-compatible Go binary running at `15,075 RPS`.**

Swap one `base_url`. Zero SDK rewrites. Only **2 direct Go dependencies** (`cel-go` and `yaml.v3`), `713ns/op` zero-regex complexity scoring, `0.15ms` exact caching, and automatic multi-provider failover.

![LLM Router Cost- and Taint-Aware Gateway Architecture](docs/assets/llm-router-architecture.svg)

---

## Why LLM Router?

Most teams hit three painful walls when scaling production LLM agents:

1. **The Frontier Model Tax:** Routing simple classification, extraction, and formatting turns to frontier models wastes 30–60% of your AI bill — while Python proxy wrappers add GIL tail latency and memory bloat.
2. **Naive Routers Break Prompt Caches:** Switching models mid-session invalidates Anthropic/OpenAI prefix KV-caches, silently wiping out the savings you hoped to gain.
3. **Cost Routers Leak Regulated Data:** Pure cost routers blindly send prompts containing PII or secrets to the cheapest third-party API. LLM Router honors signed `X-Taint-State` headers to **hard-pin sensitive turns to VPC/ZDR sovereign models** (vLLM, Ollama, Bedrock, Azure VPC) and raises model robustness floors on tainted turns.

### Use LLM Router If...
- You want to cut OpenAI/Anthropic spend automatically with a drop-in OpenAI-compatible proxy (`model: "auto"`).
- You run multi-turn agents and need **KV-cache-preserving switching** plus sub-millisecond (`0.15ms`) exact caching on clean turns.
- You need hard **per-agent USD/token budgets**, automatic provider failover, and **deterministic data-residency pinning** for sensitive/tainted traffic.
- *Not for:* MCP tool authorization (use [**Veilgate**](https://github.com/Askeban/veilgate-secure-gateway)) or runtime prompt-injection IFC blocking (use [**Taintwall**](https://github.com/Askeban/taintwall)).

---

## How It Works

```text
[ OpenAI / Anthropic SDK or AI Agent (base_url = http://localhost:8090/v1) ]
   │  model: "auto" | "auto:cost" | "auto:quality"  +  optional gw_tok / X-Taint-State
   ▼
┌────────────────────────────────────────────────────────────────────────────┐
│                     LLM ROUTER (Single Go Binary)                          │
│                                                                            │
│  1. Auth & Taint Floor ──▶ Verify gw_tok (EdDSA/ES256); pin Sensitive→VPC  │
│  2. Budget & Cache     ──▶ Per-agent USD/token cap + 0.15ms Exact Cache    │
│  3. 713ns Scorer / CEL ──▶ Zero-regex complexity + KV-cache break-even     │
│  4. Stream & Failover  ──▶ Zero-buffer SSE passthrough + pool failover     │
│  5. Savings Telemetry  ──▶ GET /internal/savings/report + response headers │
└────────────────────────────────────────────────────────────────────────────┘
   │                          │                          │
   ▼                          ▼                          ▼
[ Fast / Cheap Tier ]  [ Frontier (OpenAI/Anthropic) ] [ Private VPC / Ollama ]
```

---

## 60-Second Quickstart

### 1. Build & Run
```bash
go build -o ./llm-router ./cmd/llm-router
./llm-router --validate --config configs/router.example.yaml
./llm-router --config configs/router.example.yaml
```

### 2. Point Any OpenAI SDK at `http://localhost:8090/v1`
```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8090/v1", api_key="your-key")

resp = client.chat.completions.create(
    model="auto",  # or "auto:cost" / "auto:quality"
    messages=[{"role": "user", "content": "Extract the invoice total: Total $420.00"}],
)
# Response headers include:
#   X-Router-Model: gpt-4o-mini
#   X-Router-Tier: cheap
#   X-Router-Estimated-Savings-USD: 0.000412
```

### 3. Pin Sensitive Traffic to Sovereign / Local Models (`X-Taint-State`)
```yaml
models:
  - id: "cheap-cloud"
    provider: "openai"
    upstream_model: "gpt-4o-mini"
    tier: "cheap"
    robustness_tier: 1
    zdr: false
    vpc: false
  - id: "sovereign-vpc"
    provider: "openai-compat"
    endpoint: "http://127.0.0.1:11434"   # Ollama / vLLM / Private VPC
    upstream_model: "gemma4:12b"
    tier: "frontier"
    robustness_tier: 3
    zdr: true
    vpc: true
```
- **`X-Taint-State: Sensitive`** → hard-pins strictly to `vpc: true, zdr: true` models (fails closed `403` if pool empty; bypasses exact cache).
- **`X-Taint-State: Tainted`** → enforces a minimum `robustness_tier` floor (defeats prompt-injected model downgrade).

### 4. Run Tests & Benchmarks
```bash
go test -race -count=1 ./internal/gateway/...
go test -run=^$ -bench=Benchmark -benchmem ./internal/gateway
```

---

## Verified Benchmarks

Measured on the compiled `llm-router` binary across live routing, exact caching, failover, and taint-pinning workloads:

| Metric | Verified Result |
|---|---|
| **Complexity Scorer Speed** | **`713.3 ns/op`**, `4 allocs/op` (zero regexes) |
| **Concurrent Throughput** | **`15,075 RPS`** (`0` errors) |
| **Proxy Latency (`p50`)** | **`1.05 ms`** |
| **Exact Cache Hit Latency** *(clean turns only)* | **`0.15 ms`** (`$0` upstream spend) |
| **Measured Cost Savings** *(mixed agent workload)* | **`37.5%`** vs. always-frontier baseline |
| **Binary Footprint** | Single static Go binary, **`2` direct dependencies** |

---

## LLM Router vs. Alternatives

| Capability | **LLM Router (`llm-router-go`)** | LiteLLM (Python) | OpenRouter | Portkey |
|---|---|---|---|---|
| **Runtime & Overhead** | **Single Go binary — `15,075 RPS`, `1.05 ms` p50** | Python proxy (higher memory / tail latency) | Hosted SaaS hop (`+50–150 ms`) | Hosted SaaS / Node edge |
| **Complexity Routing** | **`713 ns/op` zero-regex scorer** (`37.5%` savings) + CEL + webhook | Static / external classifier | Manual / `:nitro` `:floor` | Rule-based / load-balanced |
| **Prompt KV-Cache Protection** | **Session cache-lock break-even switching** | None | None | None |
| **Exact Cache Latency** | **`0.15 ms` in-process** (tenant-partitioned, clean-only) | External Redis hop | None | SaaS cache |
| **Taint / Residency Pinning** | **Native `X-Taint-State` + signed `gw_tok` VPC pinning** | None | None | Paid PII guardrails |
| **Data Residency** | **100% self-hosted in your VPC** | Self-hosted | Third-party cloud | SaaS default |

---

## Pluggable Routing & Provider Support

- **3 Zero-Fork Routing Strategies:** `protocol_heuristic` (default `713ns` scorer + KV-cache break-even), `cel` (in-process `cel-go` with `CostLimit(1000)`), and `webhook` (optional external RouteLLM / vLLM Semantic Router with `15ms` timeout + fail-upward fallback).
- **4 Provider Adapters:** OpenAI, Anthropic (full `/v1/messages` + SSE translation), Gemini, and OpenAI-compatible endpoints (vLLM, Ollama, Bedrock/Azure gateways).
- **Production Controls:** Per-agent & per-session USD/token budgets (`HTTP 429`), circuit-breaker failover restricted to eligible security pools, `shadow_savings` dry-run mode, and `GET /internal/savings/report`.

---

## Works Standalone. Stronger Together.

Deploy **LLM Router** alone in 15 minutes — zero external dependencies. When you're ready to feed it deterministic session taint states and secure your MCP tools, snap in the other two single-binary Go proxies over one shared wire contract (`gw_tok`, `X-Session-ID`, `traceparent`, `X-Taint-State`):

| Layer | Project | What It Owns | Standalone Superpower |
|---|---|---|---|
| **Runtime IFC Firewall** | [**Taintwall**](https://github.com/Askeban/taintwall) | Prompt-injection exfil defense & secret virtualization | `0.0%` AgentDojo ASR, `«sec:...»` wire handles, EU AI Act Art. 12 audit DAG |
| **Enterprise MCP Gateway** | [**Veilgate**](https://github.com/Askeban/veilgate-secure-gateway) | Zero-trust MCP auth, CEL RBAC & tool pinning | OIDC/SPIFFE mTLS, `1.1µs` CEL, `11,267 RPS`, HTTP/SSE/inline `stdio` |
| **LLM Cost & Residency Router** | [**LLM Router**](https://github.com/Askeban/llm-router-go) *(this repo)* | Complexity routing, caching & taint-aware pinning | `37.5%` cost savings, `713ns/op` scorer, `15,075 RPS`, `0.15ms` cache |

```text
                    ┌──▶ [ LLM Router (Cost / Failover / Residency) ] ──▶ OpenAI / Anthropic / vLLM
[ AI Agent ] ──▶ [ Taintwall (Runtime IFC Firewall) ]
                    └──▶ [ Veilgate (MCP OIDC / SPIFFE / CEL RBAC) ]  ──▶ Corp & 3rd-Party MCP Servers
```

*Veilgate proves **who**; Taintwall proves **why**; LLM Router proves **where**.*

**How They Interoperate Out of the Box:**
- **With [Taintwall](https://github.com/Askeban/taintwall):** Consumes `X-Taint-State` and signed Mode B `gw_tok.<jwt>` tokens to automatically pin `Sensitive` turns to private VPC/ZDR models (vLLM/Ollama/Bedrock) and raise `robustness_tier` floors on `Tainted` turns.
- **With [Veilgate](https://github.com/Askeban/veilgate-secure-gateway):** Shares EdDSA/ES256 `gw_tok.<jwt>` identity and W3C `traceparent` so per-agent USD budgets and MCP RBAC audit trails correlate under one `X-Session-ID`.
- **Zero Lock-In:** Use 1, 2, or all 3 — every binary runs standalone in 15 minutes with zero shared database or control-plane daemon required.

---

## License
Apache License 2.0 — see [LICENSE](LICENSE).
