# llm-router-go — Cost + Cache-Aware + Taint-Pinned LLM Router

A self-hosted, single-binary Go OpenAI-compatible LLM router designed to cut agent inference spend **without breaking prompt caches or leaking sensitive/tainted prompts**.

Part of the composable 3-product Go runtime control plane alongside **[Taintwall](https://github.com/Askeban/taintwall)** (Runtime IFC & `«sec:h1»` handles) and **[Veilgate](https://github.com/Askeban/veilgate-secure-gateway)** (Enterprise MCP Gateway).

## Core Differentiators
1. **Cache-Lock Break-Even Switching:** Tracks warm provider KV-cache prefix hashes per `X-Session-ID` and avoids switching down when doing so would lose Anthropic/OpenAI prompt-cache discounts.
2. **Taint-Pinned Security Floors (`X-Taint-State` + `gw_tok.<jwt>`):**
   - `sensitive` → hard-pins to VPC/ZDR-compliant models (fail-closed `403` if pool empty).
   - `tainted` → enforces a minimum `robustness_tier` floor (defeats adversarial model downgrade).
   - Verifies Taintwall Mode B `gw_tok.<jwt>` (strictly `EdDSA` / `ES256` + bounded `jti` replay cache).
3. **Pluggable Routing Strategies (Zero-Fork YAML):**
   - `protocol_heuristic` (default, pure Go — wraps `TaskClassifier` + non-spoofable wire signals)
   - `cel` (in-process `cel-go` rules with `CostLimit(1000)`)
   - `webhook` (optional external RouteLLM / vLLM Semantic Router scorer with `15ms` timeout + fail-upward fallback)
   - Optional non-streaming deterministic tool-call JSON cascade (capped per session).
4. **4 v1 Provider Adapters + Resilience:** OpenAI, Anthropic (`/v1/messages` translation), Gemini, and OpenAI-compat/vLLM (with SSE streaming pass-through, pool-restricted failover, per-agent USD/token budgets, clean-only exact cache, and `GET /internal/savings/report`).

## Quick Start
```bash
go build -o ./llm-router ./cmd/llm-router
./llm-router --validate --config configs/router.example.yaml
./llm-router --config configs/router.example.yaml
```

Point any OpenAI SDK at `http://localhost:8090/v1` with `model: "auto"` (or `"auto:cost"`, `"auto:quality"`).

## Test & Benchmark
```bash
go test -race -count=1 ./internal/gateway/...
go test -run=^$ -bench=BenchmarkRoute -benchmem ./internal/gateway
```

## License
Licensed under the [Apache License 2.0](LICENSE).
