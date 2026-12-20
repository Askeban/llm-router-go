package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testModels(cheapURL, balancedURL, frontierURL, vpcURL string) []ModelConfig {
	return []ModelConfig{
		{
			ID:                   "cheap-mini",
			Provider:             ProviderOpenAI,
			Endpoint:             cheapURL,
			UpstreamModel:        "gpt-4o-mini",
			Tier:                 TierCheap,
			RobustnessTier:       1,
			ZDR:                  false,
			VPC:                  false,
			InputCostPer1M:       0.15,
			CachedInputCostPer1M: 0.075,
			OutputCostPer1M:      0.60,
		},
		{
			ID:                   "anthropic-bal",
			Provider:             ProviderAnthropic,
			Endpoint:             balancedURL,
			UpstreamModel:        "claude-sonnet-4",
			Tier:                 TierBalanced,
			RobustnessTier:       2,
			ZDR:                  false,
			VPC:                  false,
			InputCostPer1M:       3.00,
			CachedInputCostPer1M: 0.30,
			OutputCostPer1M:      15.00,
		},
		{
			ID:                   "frontier-pro",
			Provider:             ProviderOpenAI,
			Endpoint:             frontierURL,
			UpstreamModel:        "gpt-5-pro",
			Tier:                 TierFrontier,
			RobustnessTier:       3,
			ZDR:                  false,
			VPC:                  false,
			InputCostPer1M:       10.00,
			CachedInputCostPer1M: 1.00,
			OutputCostPer1M:      30.00,
		},
		{
			ID:                   "vpc-vllm",
			Provider:             ProviderOpenAICompat,
			Endpoint:             vpcURL,
			UpstreamModel:        "llama-3.3-70b-vpc",
			Tier:                 TierBalanced,
			RobustnessTier:       3,
			ZDR:                  true,
			VPC:                  true,
			InputCostPer1M:       0.50,
			CachedInputCostPer1M: 0.10,
			OutputCostPer1M:      0.50,
		},
	}
}

func TestGateway_ComplexityRoutingAndSavings(t *testing.T) {
	cheapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, ChatResponse{
			ID:    "c1",
			Model: "gpt-4o-mini",
			Choices: []ChatChoice{{
				Message:      ChatMessage{Role: "assistant", Content: json.RawMessage(`"hi!"`)},
				FinishReason: "stop",
			}},
			Usage: ChatUsage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
		})
	}))
	defer cheapSrv.Close()

	frontierSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, ChatResponse{
			ID:    "f1",
			Model: "gpt-5-pro",
			Choices: []ChatChoice{{
				Message:      ChatMessage{Role: "assistant", Content: json.RawMessage(`"refactored!"`)},
				FinishReason: "stop",
			}},
			Usage: ChatUsage{PromptTokens: 500, CompletionTokens: 400, TotalTokens: 900},
		})
	}))
	defer frontierSrv.Close()

	cfg := &Config{
		Models: testModels(cheapSrv.URL, frontierSrv.URL, frontierSrv.URL, frontierSrv.URL),
		Routing: RoutingConfig{
			Strategy:      StrategyProtocolHeuristic,
			MinConfidence: 0.40,
		},
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. Simple prompt -> cheap tier
	r1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto:cost","messages":[{"role":"user","content":"say hello"}]}`))
	w1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w1, r1)
	if w1.Code != http.StatusOK || w1.Header().Get("X-Router-Model") != "cheap-mini" {
		t.Fatalf("expected cheap-mini for simple prompt, got code=%d model=%q body=%s", w1.Code, w1.Header().Get("X-Router-Model"), w1.Body.String())
	}

	// 2. Complex coding + tools prompt -> frontier tier
	r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","tools":[{},{},{}],"messages":[{"role":"user","content":"architect and debug a distributed consensus algorithm in Rust with lock-free optimization and benchmark analysis"}]}`))
	w2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w2, r2)
	if w2.Code != http.StatusOK || w2.Header().Get("X-Router-Tier") != TierFrontier {
		t.Fatalf("expected frontier tier for complex coding+tools prompt, got code=%d tier=%q reason=%q", w2.Code, w2.Header().Get("X-Router-Tier"), w2.Header().Get("X-Router-Reason"))
	}

	// 3. Ex3 regression: terse expert Rust Raft prompt + 3 tools -> MUST route to frontier tier
	r3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","tools":[{"type":"function"},{"type":"function"},{"type":"function"}],"messages":[{"role":"user","content":"Architect and debug a lock-free Raft consensus algorithm in Rust with formal invariants and benchmark optimization"}]}`))
	w3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w3, r3)
	if w3.Code != http.StatusOK || w3.Header().Get("X-Router-Tier") != TierFrontier {
		t.Fatalf("Ex3 regression: expected frontier tier, got code=%d tier=%q model=%q reason=%q", w3.Code, w3.Header().Get("X-Router-Tier"), w3.Header().Get("X-Router-Model"), w3.Header().Get("X-Router-Reason"))
	}

	// Verify savings report
	rw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/internal/savings/report", nil))
	var rep SavingsReport
	if err := json.Unmarshal(rw.Body.Bytes(), &rep); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if rep.TotalRequests != 3 || rep.EstimatedSavingsUSD <= 0 {
		t.Fatalf("expected positive savings across 3 requests, got: %+v", rep)
	}
}

func TestGateway_TaintSecurityFloorAndGwTokReplay(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}

	var vpcHits atomic.Int32
	var cheapHits atomic.Int32
	cheapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cheapHits.Add(1)
		writeJSON(w, http.StatusOK, ChatResponse{ID: "c", Choices: []ChatChoice{{Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)}}}})
	}))
	defer cheapSrv.Close()
	vpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vpcHits.Add(1)
		writeJSON(w, http.StatusOK, ChatResponse{ID: "v", Choices: []ChatChoice{{Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"vpc-ok"`)}}}})
	}))
	defer vpcSrv.Close()

	cfg := &Config{
		Auth: AuthConfig{
			RequireGwTokForTaint: true,
			Issuer:               "taintwall",
			Audience:             "llm-router",
			Ed25519PublicKeys: map[string]string{
				"tw-1": base64.StdEncoding.EncodeToString(pub),
			},
		},
		Models: testModels(cheapSrv.URL, cheapSrv.URL, cheapSrv.URL, vpcSrv.URL),
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. Forged X-Taint-State: clean without gw_tok -> 401 fail-closed
	rForge := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`))
	rForge.Header.Set("X-Taint-State", "clean")
	wForge := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wForge, rForge)
	if wForge.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated taint header, got %d", wForge.Code)
	}

	// 2. Valid gw_tok with sensitive+tainted -> pinned to vpc-vllm (cheap never hit!)
	tok, _ := MintEd25519GwTok("tw-1", priv, map[string]any{
		"sub":   "agent-1",
		"sid":   "sess_12345678",
		"jti":   "jti-sec-1",
		"iss":   "taintwall",
		"aud":   "llm-router",
		"exp":   time.Now().Add(5 * time.Minute).Unix(),
		"taint": "tainted+sensitive",
	})
	rSens := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto:cost","messages":[{"role":"user","content":"hi"}]}`))
	rSens.Header.Set("Authorization", "Bearer "+tok)
	// Attempt to downgrade via header (must be ignored by monotonic lattice join)
	rSens.Header.Set("X-Taint-State", "clean")
	wSens := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wSens, rSens)
	if wSens.Code != http.StatusOK || wSens.Header().Get("X-Router-Model") != "vpc-vllm" {
		t.Fatalf("expected vpc-vllm pin, got code=%d model=%q body=%s", wSens.Code, wSens.Header().Get("X-Router-Model"), wSens.Body.String())
	}
	if cheapHits.Load() != 0 || vpcHits.Load() != 1 {
		t.Fatalf("expected cheap=0 vpc=1, got cheap=%d vpc=%d", cheapHits.Load(), vpcHits.Load())
	}

	// 3. Replaying same jti -> 401 fail-closed
	rReplay := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`))
	rReplay.Header.Set("Authorization", "Bearer "+tok)
	wReplay := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wReplay, rReplay)
	if wReplay.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on gw_tok replay, got %d", wReplay.Code)
	}

	// 4. Sensitive taint when NO VPC/ZDR model exists -> 403 fail-closed
	noVPCCfg := &Config{
		Models: []ModelConfig{{
			ID: "pub-only", Provider: ProviderOpenAI, Endpoint: cheapSrv.URL, Tier: TierFrontier, RobustnessTier: 3, VPC: false, ZDR: false,
		}},
	}
	noVPCSrv, _ := NewServer(noVPCCfg)
	r403 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`))
	r403.Header.Set("X-Taint-State", "sensitive")
	w403 := httptest.NewRecorder()
	noVPCSrv.Handler().ServeHTTP(w403, r403)
	if w403.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when no compliant VPC/ZDR model exists, got %d", w403.Code)
	}
}

func TestGateway_CacheLockStickinessAndTaintEviction(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, ChatResponse{
			ID:      "r",
			Choices: []ChatChoice{{Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)}}},
			Usage:   ChatUsage{PromptTokens: 10000, CompletionTokens: 20},
		})
	}))
	defer okSrv.Close()

	cfg := &Config{
		Models: testModels(okSrv.URL, okSrv.URL, okSrv.URL, okSrv.URL),
		Routing: RoutingConfig{
			CacheMarginUSD:  0.0005,
			CacheTTLSeconds: 300,
			MinConfidence:   0.40,
		},
	}
	srv, _ := NewServer(cfg)

	bigSystem := strings.Repeat("You are an enterprise SRE assistant. ", 600)
	body := fmt.Sprintf(`{"model":"auto:cost","messages":[{"role":"system","content":%q},{"role":"user","content":"hello"}]}`, bigSystem)

	// Seed warm cache pin on frontier-pro (cached input $1/1M vs cold cheap $0.15/1M -> let's use anthropic-bal where cached $0.30 vs cold cheap $0.15, or manually record)
	var chat ChatRequest
	_ = json.Unmarshal([]byte(body), &chat)
	prefix := ComputePrefixHash(chat)
	// Test MemoryCacheTracker break-even directly with high-cost cold alternative vs warm cached model
	tracker := NewMemoryCacheTracker(16)
	cheapAlt := ModelConfig{ID: "alt-cold", InputCostPer1M: 1.00, CachedInputCostPer1M: 1.00}
	warmBal := ModelConfig{ID: "warm-cached", InputCostPer1M: 3.00, CachedInputCostPer1M: 0.30}
	sessKey := BuildSessionCacheKey(&Principal{AgentID: "a1", Subject: "u1", SessionID: "sess-cache", Taint: TaintClean})
	tracker.Record(sessKey, prefix, "warm-cached", 10000, 5*time.Minute)

	// Cold alt costs $0.010, warm cached costs $0.003 => MUST pin warm-cached!
	pinnedID, saved, ok := tracker.Lookup(sessKey, prefix, []ModelConfig{cheapAlt, warmBal}, 10000, cheapAlt, 0.0001)
	if !ok || pinnedID != "warm-cached" || saved <= 0 {
		t.Fatalf("expected warm-cached pin with savings, got ok=%v id=%q saved=%f", ok, pinnedID, saved)
	}

	// If taint escalates and removes warm-cached from allowed pool, pin MUST be evicted immediately!
	if _, _, ok := tracker.Lookup(sessKey, prefix, []ModelConfig{cheapAlt}, 10000, cheapAlt, 0.0001); ok {
		t.Fatal("expected pin eviction when warm model leaves allowed security pool")
	}

	// Different agent with same sessionID MUST NOT share warm cache pin!
	otherKey := BuildSessionCacheKey(&Principal{AgentID: "a2", Subject: "u2", SessionID: "sess-cache", Taint: TaintClean})
	if _, _, ok := tracker.Lookup(otherKey, prefix, []ModelConfig{cheapAlt, warmBal}, 10000, cheapAlt, 0.0001); ok {
		t.Fatal("cross-agent cache pin collision detected")
	}

	// Also verify srv doesn't panic with real HTTP call
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("X-Session-ID", "sess-cache-http")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestGateway_CascadeFailoverAnthropicSSEAndBudgets(t *testing.T) {
	// Cheap emits malformed tool-call JSON -> cascade to frontier
	cheapBadJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, ChatResponse{
			ID: "bad",
			Choices: []ChatChoice{{
				Message: ChatMessage{
					Role: "assistant",
					ToolCalls: []ToolCall{{
						ID:       "tc1",
						Type:     "function",
						Function: ToolFunction{Name: "get_weather", Arguments: "{broken json"},
					}},
				},
			}},
		})
	}))
	defer cheapBadJSON.Close()

	// Anthropic mock translates /v1/messages -> OpenAI ChatResponse
	var anthCalls atomic.Int32
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthCalls.Add(1)
		if r.URL.Path != "/v1/messages" {
			http.Error(w, "expected /v1/messages", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":          "msg_1",
			"model":       "claude-sonnet-4",
			"stop_reason": "end_turn",
			"content":     []map[string]string{{"type": "text", "text": "hello from claude"}},
			"usage":       map[string]int{"input_tokens": 50, "output_tokens": 20},
		})
	}))
	defer anthSrv.Close()

	// Primary failing server -> triggers failover
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer failSrv.Close()

	// Streaming SSE server
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"s1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer sseSrv.Close()

	t.Run("Deterministic tool-call JSON cascade", func(t *testing.T) {
		cfg := &Config{
			Routing: RoutingConfig{EnableCascade: true, MaxCascadesPerSession: 1, MinConfidence: 0.40},
			Models: []ModelConfig{
				{ID: "cheap", Provider: ProviderOpenAI, Endpoint: cheapBadJSON.URL, Tier: TierCheap, RobustnessTier: 1, InputCostPer1M: 0.15, OutputCostPer1M: 0.60},
				{ID: "bal-anth", Provider: ProviderAnthropic, Endpoint: anthSrv.URL, Tier: TierBalanced, RobustnessTier: 2, InputCostPer1M: 3.0, OutputCostPer1M: 15.0},
			},
		}
		srv, _ := NewServer(cfg)
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto:cost","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("X-Session-ID", "sess-casc-1")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)

		if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("X-Router-Reason"), "cascade:") || !strings.Contains(w.Body.String(), "hello from claude") {
			t.Fatalf("expected cascade to anthropic, got code=%d reason=%q body=%s", w.Code, w.Header().Get("X-Router-Reason"), w.Body.String())
		}
	})

	t.Run("Failover on 429 & Anthropic translation", func(t *testing.T) {
		cfg := &Config{
			Models: []ModelConfig{
				{ID: "primary-429", Provider: ProviderOpenAI, Endpoint: failSrv.URL, Tier: TierBalanced, RobustnessTier: 2},
				{ID: "backup-anth", Provider: ProviderAnthropic, Endpoint: anthSrv.URL, Tier: TierFrontier, RobustnessTier: 3},
			},
		}
		srv, _ := NewServer(cfg)
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"primary-429","messages":[{"role":"user","content":"ping"}]}`))
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello from claude") {
			t.Fatalf("expected failover to anthropic, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("SSE streaming pass-through", func(t *testing.T) {
		cfg := &Config{
			Models: []ModelConfig{
				{ID: "sse-m", Provider: ProviderOpenAI, Endpoint: sseSrv.URL, Tier: TierCheap, RobustnessTier: 1},
			},
		}
		srv, _ := NewServer(cfg)
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "data: [DONE]") {
			t.Fatalf("expected SSE pass-through, got %d: %s", w.Code, w.Body.String())
		}
	})

	t.Run("Anthropic SSE streaming translation", func(t *testing.T) {
		anthSSE := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_sse_1\"}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello \"}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Claude!\"}}\n\n"))
			_, _ = w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
		}))
		defer anthSSE.Close()

		cfg := &Config{
			Models: []ModelConfig{
				{ID: "claude-stream", Provider: ProviderAnthropic, Endpoint: anthSSE.URL, UpstreamModel: "claude-sonnet-4", Tier: TierBalanced, RobustnessTier: 2},
			},
		}
		srv, _ := NewServer(cfg)
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"claude-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.Contains(body, `"object":"chat.completion.chunk"`) || !strings.Contains(body, `"content":"Hello "`) || !strings.Contains(body, `"content":"Claude!"`) || !strings.Contains(body, "data: [DONE]") {
			t.Fatalf("unexpected Anthropic translated SSE: code=%d body=%s", w.Code, body)
		}
	})

	t.Run("Budget cap returns 429 & Clean-only Exact Cache", func(t *testing.T) {
		var calls atomic.Int32
		okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			writeJSON(w, http.StatusOK, ChatResponse{ID: "ok", Usage: ChatUsage{PromptTokens: 1000, CompletionTokens: 1000}})
		}))
		defer okSrv.Close()

		cfg := &Config{
			ExactCache: ExactCacheConfig{Enabled: true, MaxEntries: 64, TTLSeconds: 60},
			Budgets:    BudgetConfig{DefaultMaxUSD: 0.001},
			Models: []ModelConfig{
				{ID: "m1", Provider: ProviderOpenAI, Endpoint: okSrv.URL, Tier: TierFrontier, RobustnessTier: 3, VPC: true, InputCostPer1M: 5.0, OutputCostPer1M: 5.0},
			},
		}
		srv, _ := NewServer(cfg)

		// First clean call -> miss (stores exact cache, exceeds $0.001 budget on spend)
		r1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`))
		r1.Header.Set("X-Agent-ID", "agent-budget")
		w1 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w1, r1)
		if w1.Code != http.StatusOK {
			t.Fatalf("expected first call 200, got %d", w1.Code)
		}

		// Second call by same agent -> 429 budget exceeded
		r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`))
		r2.Header.Set("X-Agent-ID", "agent-budget")
		w2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w2, r2)
		if w2.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 budget exceeded, got %d", w2.Code)
		}

		// Different agent, clean call -> hits upstream once, then exact cache hit
		r3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`))
		r3.Header.Set("X-Agent-ID", "agent-clean")
		w3 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w3, r3)
		if w3.Code != http.StatusOK || calls.Load() != 2 {
			t.Fatalf("expected upstream hit for new tenant (tenant isolation), got calls=%d", calls.Load())
		}

		// Sensitive turn bypasses exact cache completely
		r4 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"secret"}]}`))
		r4.Header.Set("X-Agent-ID", "agent-sens")
		r4.Header.Set("X-Taint-State", "sensitive")
		w4 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w4, r4)
		if w4.Header().Get("X-Router-Exact-Cache") == "hit" {
			t.Fatal("sensitive turn must never hit exact cache")
		}
	})
}

func TestGateway_CELRoutingStrategy(t *testing.T) {
	cfg := &Config{
		Routing: RoutingConfig{
			Strategy: StrategyCEL,
			CELRules: []CELRuleSpec{
				{ID: "tainted-frontier", When: "taint.tainted", TargetTier: TierFrontier},
				{ID: "small-cheap", When: "req.token_estimate < 50", TargetTier: TierCheap},
			},
		},
		Models: testModels("http://cheap", "http://bal", "http://frontier", "http://vpc"),
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer CEL: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	dec, _, _, _, err := srv.SelectModel(req, ChatRequest{
		Model:    "auto",
		Messages: []ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	}, &Principal{Taint: TaintClean})
	if err != nil || dec.ModelID != "cheap-mini" || dec.Reason != "cel:small-cheap" {
		t.Fatalf("expected cel:small-cheap -> cheap-mini, got dec=%+v err=%v", dec, err)
	}

	dec2, _, _, _, err := srv.SelectModel(req, ChatRequest{
		Model:    "auto",
		Messages: []ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	}, &Principal{Taint: TaintUntrusted})
	if err != nil || dec2.ModelID != "frontier-pro" || dec2.Reason != "cel:tainted-frontier" {
		t.Fatalf("expected cel:tainted-frontier -> frontier-pro, got dec=%+v err=%v", dec2, err)
	}
}

func TestGateway_SecurityHardeningRegressions(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}

	t.Run("Duplicate X-Taint-State joins monotonically", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Add("X-Taint-State", "clean")
		r.Header.Add("X-Taint-State", "sensitive")
		p, err := ExtractPrincipalAndTaint(r, nil, false)
		if err != nil || !p.Taint.IsSensitive() {
			t.Fatalf("expected sensitive from duplicate header join, got p=%+v err=%v", p, err)
		}
	})

	t.Run("Verified gw_tok ignores spoofed X-Agent-ID header", func(t *testing.T) {
		v, _ := NewGwTokVerifier(AuthConfig{
			Issuer:            "taintwall",
			Audience:          "llm-router",
			Ed25519PublicKeys: map[string]string{"k1": base64.StdEncoding.EncodeToString(pub)},
		})
		tok, _ := MintEd25519GwTok("k1", priv, map[string]any{
			"sub":      "real-sub",
			"agent_id": "real-agent",
			"sid":      "real-sid",
			"jti":      "jti-spoof-1",
			"iss":      "taintwall",
			"aud":      "llm-router",
			"exp":      time.Now().Add(2 * time.Minute).Unix(),
		})
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Agent-ID", "victim-agent")
		r.Header.Set("X-Session-ID", "victim-sid")
		p, err := ExtractPrincipalAndTaint(r, v, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if p.AgentID != "real-agent" || p.SessionID != "real-sid" {
			t.Fatalf("spoofed header overwrote verified identity: %+v", p)
		}
	})

	t.Run("WebhookStrategy skips external webhook on sensitive taint", func(t *testing.T) {
		var hit atomic.Int32
		wh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hit.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"model_id": "vpc-vllm"})
		}))
		defer wh.Close()

		ws := NewWebhookStrategy(wh.URL, 50, nil)
		dec, err := ws.Route(rContext(), RouteReq{
			Principal:      &Principal{Taint: TaintSensitive},
			LastUserPrompt: "SSN 123-45-6789",
		}, []ModelConfig{{ID: "vpc-vllm", Tier: TierBalanced, VPC: true, RobustnessTier: 3}})
		if err != nil || hit.Load() != 0 || dec.Reason != "webhook_skipped_sensitive_fail_upward" {
			t.Fatalf("expected webhook skip on sensitive taint, hit=%d dec=%+v err=%v", hit.Load(), dec, err)
		}
	})

	t.Run("Streaming requests charge budget", func(t *testing.T) {
		sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"long streamed payload\"}}]}\n\ndata: [DONE]\n\n"))
		}))
		defer sseSrv.Close()

		cfg := &Config{
			Budgets: BudgetConfig{DefaultMaxUSD: 0.00001},
			Models: []ModelConfig{{
				ID: "s1", Provider: ProviderOpenAI, Endpoint: sseSrv.URL, Tier: TierCheap,
				InputCostPer1M: 10.0, OutputCostPer1M: 10.0,
			}},
		}
		srv, _ := NewServer(cfg)

		r1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true,"messages":[{"role":"user","content":"stream me"}]}`))
		r1.Header.Set("X-Agent-ID", "stream-agent")
		w1 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w1, r1)
		if w1.Code != http.StatusOK {
			t.Fatalf("expected first stream 200, got %d", w1.Code)
		}

		r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true,"messages":[{"role":"user","content":"again"}]}`))
		r2.Header.Set("X-Agent-ID", "stream-agent")
		w2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w2, r2)
		if w2.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 on second stream after budget exhausted, got %d", w2.Code)
		}
	})
}

func rContext() interface{ Deadline() (time.Time, bool); Done() <-chan struct{}; Err() error; Value(any) any } {
	return httptest.NewRequest(http.MethodGet, "/", nil).Context()
}

func BenchmarkRoute_HotPath(b *testing.B) {
	cfg := &Config{
		Models: testModels("http://cheap", "http://bal", "http://frontier", "http://vpc"),
		Routing: RoutingConfig{
			Strategy:      StrategyProtocolHeuristic,
			MinConfidence: 0.40,
		},
	}
	srv, err := NewServer(cfg)
	if err != nil {
		b.Fatalf("NewServer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	chat := ChatRequest{
		Model:    "auto",
		Messages: []ChatMessage{{Role: "user", Content: json.RawMessage(`"summarize this short status update"`)}},
	}
	p := &Principal{AgentID: "bench", SessionID: "sess-bench", Taint: TaintClean}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, _, _, err := srv.SelectModel(req, chat, p); err != nil {
			b.Fatal(err)
		}
	}
}
