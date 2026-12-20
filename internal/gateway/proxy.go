package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"
)

const (
	maxFailoverAttempts = 3
	maxBudgetEntries    = 10000
	maxCascadeEntries   = 10000
)

// SavingsReport summarizes cost savings, cache preservation, and taint pinning.
type SavingsReport struct {
	TotalRequests        int64            `json:"total_requests"`
	CachePinnedRequests  int64            `json:"cache_pinned_requests"`
	ExactCacheHits       int64            `json:"exact_cache_hits"`
	SensitiveVPCPinned   int64            `json:"sensitive_vpc_pinned"`
	TaintedFloorEnforced int64            `json:"tainted_floor_enforced"`
	CascadeEscalations   int64            `json:"cascade_escalations"`
	Failovers            int64            `json:"failovers"`
	ActualCostUSD        float64          `json:"actual_cost_usd"`
	BaselineFrontierUSD  float64          `json:"baseline_frontier_usd"`
	EstimatedSavingsUSD  float64          `json:"estimated_savings_usd"`
	SavingsPercent       float64          `json:"savings_percent"`
	ModelDistribution    map[string]int64 `json:"model_distribution"`
}

type exactCacheEntry struct {
	resp      *ChatResponse
	modelID   string
	tier      string
	expiresAt time.Time
}

type agentSpend struct {
	usd    float64
	tokens int
}

// Server implements the OpenAI-compatible Cost + Cache-Aware + Taint-Pinned LLM Router.
type Server struct {
	cfg          *Config
	verifier     *GwTokVerifier
	stratMu      sync.RWMutex
	strategy     RoutingStrategy
	cacheTracker SessionCacheTracker
	escalator    EscalationVerifier
	providers    *ProviderClient
	mux          *http.ServeMux

	mu           sync.Mutex
	spendByAgent map[string]agentSpend
	cascades     map[string]int
	exactCache   map[string]exactCacheEntry
	report       SavingsReport
}

// NewServer constructs a validated Server from Config.
func NewServer(cfg *Config) (*Server, error) {
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	verifier, err := NewGwTokVerifier(cfg.Auth)
	if err != nil {
		return nil, err
	}
	heuristic := NewProtocolHeuristicStrategy(cfg.Routing.MinConfidence)

	var strat RoutingStrategy
	switch cfg.Routing.Strategy {
	case StrategyCEL:
		strat, err = NewCELStrategy(cfg.Routing.CELRules, heuristic)
		if err != nil {
			return nil, err
		}
	case StrategyWebhook:
		strat = NewWebhookStrategy(cfg.Routing.WebhookURL, cfg.Routing.WebhookTimeoutMS, heuristic)
	default:
		strat = heuristic
	}

	s := &Server{
		cfg:          cfg,
		verifier:     verifier,
		strategy:     strat,
		cacheTracker: NewMemoryCacheTracker(cfg.Routing.CacheMaxSessions),
		escalator:    &DeterministicToolCallVerifier{},
		providers:    NewProviderClient(),
		mux:          http.NewServeMux(),
		spendByAgent: make(map[string]agentSpend),
		cascades:     make(map[string]int),
		exactCache:   make(map[string]exactCacheEntry),
		report: SavingsReport{
			ModelDistribution: make(map[string]int64),
		},
	}
	s.routes()
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) getStrategy() RoutingStrategy {
	s.stratMu.RLock()
	defer s.stratMu.RUnlock()
	return s.strategy
}

// SetStrategy overrides the active RoutingStrategy thread-safely.
func (s *Server) SetStrategy(st RoutingStrategy) {
	s.stratMu.Lock()
	defer s.stratMu.Unlock()
	s.strategy = st
}

// Verifier exposes the GwTokVerifier (useful for injecting test keys).
func (s *Server) Verifier() *GwTokVerifier { return s.verifier }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "healthy", "mode": s.cfg.Mode, "strategy": s.getStrategy().Name()})
	})
	s.mux.HandleFunc("GET /livez", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "alive"})
	})
	s.mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	s.mux.HandleFunc("GET /v1/models", s.handleListModels)
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	s.mux.HandleFunc("GET /internal/savings/report", s.handleSavingsReport)
}

func (s *Server) handleListModels(w http.ResponseWriter, _ *http.Request) {
	items := make([]map[string]any, 0, len(s.cfg.Models)+4)
	for _, alias := range []string{"auto", "auto:cost", "auto:balanced", "auto:quality"} {
		items = append(items, map[string]any{"id": alias, "object": "model", "owned_by": "llm-router-go"})
	}
	for _, m := range s.cfg.Models {
		if !m.IsEnabled() {
			continue
		}
		items = append(items, map[string]any{
			"id":       m.ID,
			"object":   "model",
			"owned_by": m.Provider,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": items})
}

func (s *Server) handleSavingsReport(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	rep := s.report
	distCopy := make(map[string]int64, len(s.report.ModelDistribution))
	for k, v := range s.report.ModelDistribution {
		distCopy[k] = v
	}
	s.mu.Unlock()
	rep.ModelDistribution = distCopy
	if rep.BaselineFrontierUSD > 0 {
		rep.SavingsPercent = (rep.EstimatedSavingsUSD / rep.BaselineFrontierUSD) * 100.0
	}
	writeJSON(w, http.StatusOK, rep)
}

// SelectModel executes Stages 1–3 (Security/Taint Gate -> Cache-Lock -> Pluggable Strategy)
// without performing upstream network I/O.
func (s *Server) SelectModel(r *http.Request, chat ChatRequest, p *Principal) (Decision, []ModelConfig, ModelConfig, float64, error) {
	req := BuildRouteReq(chat, p, s.cfg.Routing.DefaultPriority)
	return s.selectModelPrecomputed(r, req, ComputePrefixHash(chat), p)
}

func (s *Server) selectModelPrecomputed(r *http.Request, req RouteReq, prefixHash [32]byte, p *Principal) (Decision, []ModelConfig, ModelConfig, float64, error) {
	// Stage 1: Hard Security / Taint Gate (non-overridable)
	pool, err := FilterPoolBySecurity(s.cfg.Models, p.Taint, req.HasToolHistory, p.Verified, s.cfg.Routing.StandaloneToolFloor)
	if err != nil {
		return Decision{}, nil, ModelConfig{}, 0, err
	}

	// Stage 2: Prompt-Cache Break-Even Stickiness (tenant + taint isolated)
	cacheKey := BuildSessionCacheKey(p)
	cheap := cheapestModel(pool)
	if cacheKey != "" {
		if warmID, savedUSD, ok := s.cacheTracker.Lookup(cacheKey, prefixHash, pool, req.EstInputTokens, cheap, s.cfg.Routing.CacheMarginUSD); ok {
			wm, _ := findModel(pool, warmID)
			return Decision{
				ModelID:      wm.ID,
				Tier:         wm.Tier,
				Confidence:   1.0,
				Reason:       "cache_lock_pin",
				CachePinned:  true,
				AllowCascade: false,
			}, pool, wm, savedUSD, nil
		}
	}

	// Stage 3: Pluggable RoutingStrategy
	dec, err := s.getStrategy().Route(r.Context(), req, pool)
	if err != nil {
		best := highestTierModel(pool)
		dec = Decision{ModelID: best.ID, Tier: best.Tier, Confidence: 0, Reason: "strategy_err_fail_upward"}
	}
	chosen, ok := findModel(pool, dec.ModelID)
	if !ok {
		chosen = highestTierModel(pool)
		dec.ModelID = chosen.ID
		dec.Tier = chosen.Tier
		dec.Reason = "invalid_model_fail_upward"
	}

	return dec, pool, chosen, 0, nil
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	// Stage 1a: Verify gw_tok / resolve taint monotonically
	principal, err := ExtractPrincipalAndTaint(r, s.verifier, s.cfg.Auth.RequireGwTokForTaint)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": err.Error(), "type": "auth_error"}})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]any{"message": "request body too large"}})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "failed to read body"}})
		return
	}
	var chat ChatRequest
	if err := json.Unmarshal(body, &chat); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "invalid JSON request"}})
		return
	}
	if len(chat.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "messages array is required"}})
		return
	}

	routeReq := BuildRouteReq(chat, principal, s.cfg.Routing.DefaultPriority)
	prefixHash := ComputePrefixHash(chat)

	// Stages 1–3: Security Gate -> Cache-Lock -> Strategy
	dec, pool, chosen, cacheSavedUSD, err := s.selectModelPrecomputed(r, routeReq, prefixHash, principal)
	if err != nil {
		if errors.Is(err, ErrNoCompliantModel) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"message": err.Error(), "type": "security_policy_error"}})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"message": "routing error"}})
		return
	}

	baselineModel := enabledBaselineModel(s.cfg.Models)
	cacheKey := BuildSessionCacheKey(principal)

	// Enforce budget gate BEFORE exact cache so over-budget agents cannot bypass limits via cache hits.
	if err := s.checkBudgetOnly(principal.AgentID); err != nil {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"message": err.Error(), "type": "budget_exceeded"}})
		return
	}

	// Tenant+Subject+Taint-partitioned exact cache over raw body (STRICTLY Clean non-streaming turns only)
	exactKey := ""
	if s.cfg.ExactCache.Enabled && !chat.Stream && principal.Taint == TaintClean {
		exactKey = computeExactCacheKey(principal, body)
		if entry, ok := s.getExactCache(exactKey); ok {
			estBaseline := baselineModel.EstimateTotalCost(entry.resp.Usage.PromptTokens, entry.resp.Usage.CompletionTokens, false)
			dec.ModelID = entry.modelID
			dec.Tier = entry.tier
			s.recordMetrics(principal, dec, entry.modelID, 0, estBaseline, true, false, false)
			setRouterHeaders(w, dec, estBaseline)
			w.Header().Set("X-Router-Taint-State", principal.Taint.String())
			w.Header().Set("X-Router-Exact-Cache", "hit")
			writeJSON(w, http.StatusOK, entry.resp)
			return
		}
	}

	// Atomically check & reserve estimated budget before dispatch (closes TOCTOU race).
	estReserveUSD := chosen.EstimateInputCost(routeReq.EstInputTokens, dec.CachePinned)
	if err := s.reserveBudget(principal.AgentID, estReserveUSD, routeReq.EstInputTokens); err != nil {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"message": err.Error(), "type": "budget_exceeded"}})
		return
	}

	// Streaming SSE pass-through (no mid-stream cascade rollback; charges budget on return)
	if chat.Stream {
		candidates := buildFailoverOrder(chosen, pool, maxFailoverAttempts)
		var lastErr error
		for i, cand := range candidates {
			attemptDec := dec
			attemptDec.ModelID = cand.ID
			attemptDec.Tier = cand.Tier
			attemptCached := dec.CachePinned && i == 0
			if i > 0 {
				attemptDec.CachePinned = false
				attemptDec.Reason = "failover"
			}
			extra := http.Header{}
			setHeaderMap(extra, attemptDec, cacheSavedUSD)
			extra.Set("X-Router-Taint-State", principal.Taint.String())

			status, bytesSent, streamErr := s.providers.DispatchStream(r.Context(), w, cand, chat, r.Header, extra, principal)
			if streamErr == nil || status == http.StatusOK {
				estOutToks := bytesSent / 4
				actualCost := cand.EstimateTotalCost(routeReq.EstInputTokens, estOutToks, attemptCached)
				baselineCost := baselineModel.EstimateTotalCost(routeReq.EstInputTokens, estOutToks, false)
				s.reconcileBudget(principal.AgentID, estReserveUSD, routeReq.EstInputTokens, actualCost, routeReq.EstInputTokens+estOutToks)
				s.cacheTracker.Record(cacheKey, prefixHash, cand.ID, routeReq.EstInputTokens, s.cfg.CacheTTL())
				s.recordMetrics(principal, attemptDec, cand.ID, actualCost, baselineCost, false, false, i > 0)
				return
			}
			lastErr = streamErr
			if !isRetryableStatus(status) {
				break
			}
		}
		s.reconcileBudget(principal.AgentID, estReserveUSD, routeReq.EstInputTokens, 0, 0)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]any{"message": fmt.Sprintf("all compliant upstreams failed: %v", lastErr)}})
		return
	}

	// Non-streaming dispatch with capped failover strictly within allowed pool
	candidates := buildFailoverOrder(chosen, pool, maxFailoverAttempts)
	var (
		resp        *ChatResponse
		usedModel   ModelConfig
		didFailover bool
		didCascade  bool
		totalSpend  float64
		totalToks   int
		lastErr     error
	)

	for i, cand := range candidates {
		rResp, status, callErr := s.providers.Dispatch(r.Context(), cand, chat, r.Header, principal)
		if callErr == nil {
			resp = rResp
			usedModel = cand
			didFailover = i > 0
			break
		}
		lastErr = callErr
		if status != 0 && !isRetryableStatus(status) {
			break
		}
	}
	if resp == nil {
		s.reconcileBudget(principal.AgentID, estReserveUSD, routeReq.EstInputTokens, 0, 0)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]any{"message": "all compliant upstreams failed"}})
		_ = lastErr
		return
	}

	inToks := resp.Usage.PromptTokens
	outToks := resp.Usage.CompletionTokens
	if inToks == 0 {
		inToks = routeReq.EstInputTokens
	}
	useCachedDiscount := dec.CachePinned && !didFailover
	totalSpend += usedModel.EstimateTotalCost(inToks, outToks, useCachedDiscount)
	totalToks += inToks + outToks

	// Optional Deterministic Tool-Call JSON Cascade (capped per verified session/agent)
	if s.cfg.Routing.EnableCascade && dec.AllowCascade && s.escalator != nil {
		if escalate, reason := s.escalator.ShouldEscalate(r.Context(), routeReq, resp); escalate {
			cascadeKey := principal.AgentID + "\x00" + principal.SessionID
			if s.consumeCascadeBudget(cascadeKey) {
				if higher, hErr := nextHigherModel(pool, usedModel.ID); hErr == nil {
					if hResp, _, dErr := s.providers.Dispatch(r.Context(), higher, chat, r.Header, principal); dErr == nil {
						resp = hResp
						usedModel = higher
						hIn := hResp.Usage.PromptTokens
						if hIn == 0 {
							hIn = routeReq.EstInputTokens
						}
						// Charge BOTH the discarded first call AND the escalated call.
						totalSpend += higher.EstimateTotalCost(hIn, hResp.Usage.CompletionTokens, false)
						totalToks += hIn + hResp.Usage.CompletionTokens
						inToks = hIn
						outToks = hResp.Usage.CompletionTokens
						dec.Reason = "cascade:" + reason
						didCascade = true
						useCachedDiscount = false
					}
				}
			}
		}
	}

	// Update reported decision metadata to reflect actual model used after failover/cascade
	dec.ModelID = usedModel.ID
	dec.Tier = usedModel.Tier
	dec.CachePinned = useCachedDiscount
	if didFailover && !didCascade {
		dec.Reason = "failover"
	}

	// Record warm prompt cache pin for subsequent turns in session
	s.cacheTracker.Record(cacheKey, prefixHash, usedModel.ID, resp.Usage.PromptTokens, s.cfg.CacheTTL())

	// Store in exact cache strictly for clean turns
	if exactKey != "" {
		s.putExactCache(exactKey, resp, usedModel.ID, usedModel.Tier)
	}

	baselineCost := baselineModel.EstimateTotalCost(inToks, outToks, false)
	savedUSD := baselineCost - totalSpend
	if savedUSD < 0 {
		savedUSD = 0
	}

	s.reconcileBudget(principal.AgentID, estReserveUSD, routeReq.EstInputTokens, totalSpend, totalToks)
	s.recordMetrics(principal, dec, usedModel.ID, totalSpend, baselineCost, false, didCascade, didFailover)

	setRouterHeaders(w, dec, savedUSD)
	w.Header().Set("X-Router-Taint-State", principal.Taint.String())
	if s.cfg.Mode == ModeShadowSavings {
		w.Header().Set("X-Router-Mode", ModeShadowSavings)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) checkBudgetOnly(agentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp := s.spendByAgent[agentID]
	limitUSD := s.cfg.Budgets.DefaultMaxUSD
	if override, ok := s.cfg.Budgets.AgentLimits[agentID]; ok {
		limitUSD = override
	}
	if limitUSD > 0 && sp.usd >= limitUSD {
		return fmt.Errorf("agent %q exceeded USD budget", agentID)
	}
	if s.cfg.Budgets.DefaultMaxTokens > 0 && sp.tokens >= s.cfg.Budgets.DefaultMaxTokens {
		return fmt.Errorf("agent %q exceeded token budget", agentID)
	}
	return nil
}

func (s *Server) reserveBudget(agentID string, estUSD float64, estToks int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp := s.spendByAgent[agentID]
	limitUSD := s.cfg.Budgets.DefaultMaxUSD
	if override, ok := s.cfg.Budgets.AgentLimits[agentID]; ok {
		limitUSD = override
	}
	if limitUSD > 0 && sp.usd >= limitUSD {
		return fmt.Errorf("agent %q exceeded USD budget", agentID)
	}
	if s.cfg.Budgets.DefaultMaxTokens > 0 && sp.tokens >= s.cfg.Budgets.DefaultMaxTokens {
		return fmt.Errorf("agent %q exceeded token budget", agentID)
	}
	if _, exists := s.spendByAgent[agentID]; !exists && len(s.spendByAgent) >= maxBudgetEntries {
		for k := range s.spendByAgent {
			delete(s.spendByAgent, k)
			break
		}
	}
	sp.usd += estUSD
	sp.tokens += estToks
	s.spendByAgent[agentID] = sp
	return nil
}

func (s *Server) reconcileBudget(agentID string, reservedUSD float64, reservedToks int, actualUSD float64, actualToks int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp := s.spendByAgent[agentID]
	sp.usd = sp.usd - reservedUSD + actualUSD
	if sp.usd < 0 {
		sp.usd = 0
	}
	sp.tokens = sp.tokens - reservedToks + actualToks
	if sp.tokens < 0 {
		sp.tokens = 0
	}
	s.spendByAgent[agentID] = sp
}

func (s *Server) consumeCascadeBudget(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cascades[key] >= s.cfg.Routing.MaxCascadesPerSession {
		return false
	}
	if _, exists := s.cascades[key]; !exists && len(s.cascades) >= maxCascadeEntries {
		for k := range s.cascades {
			delete(s.cascades, k)
			break
		}
	}
	s.cascades[key]++
	return true
}

func (s *Server) recordMetrics(p *Principal, dec Decision, modelID string, actual, baseline float64, exactHit, cascade, failover bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.report.TotalRequests++
	s.report.ModelDistribution[modelID]++
	if dec.CachePinned {
		s.report.CachePinnedRequests++
	}
	if exactHit {
		s.report.ExactCacheHits++
	}
	if p.Taint.IsSensitive() {
		s.report.SensitiveVPCPinned++
	}
	if p.Taint.IsTainted() {
		s.report.TaintedFloorEnforced++
	}
	if cascade {
		s.report.CascadeEscalations++
	}
	if failover {
		s.report.Failovers++
	}
	s.report.ActualCostUSD += actual
	s.report.BaselineFrontierUSD += baseline
	if baseline > actual {
		s.report.EstimatedSavingsUSD += baseline - actual
	}
}

func (s *Server) getExactCache(key string) (exactCacheEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.exactCache[key]
	if !ok || time.Now().After(e.expiresAt) {
		delete(s.exactCache, key)
		return exactCacheEntry{}, false
	}
	return e, true
}

func (s *Server) putExactCache(key string, resp *ChatResponse, modelID, tier string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.exactCache[key]; !exists && len(s.exactCache) >= s.cfg.ExactCache.MaxEntries {
		for k := range s.exactCache {
			delete(s.exactCache, k)
			break
		}
	}
	s.exactCache[key] = exactCacheEntry{
		resp:      resp,
		modelID:   modelID,
		tier:      tier,
		expiresAt: time.Now().Add(s.cfg.ExactCacheTTL()),
	}
}

func computeExactCacheKey(p *Principal, rawBody []byte) string {
	h := sha256.New()
	if p != nil {
		h.Write([]byte(p.AgentID))
		h.Write([]byte{0})
		h.Write([]byte(p.Subject))
		h.Write([]byte{0})
		h.Write([]byte(p.Taint.String()))
		h.Write([]byte{0})
	}
	h.Write(rawBody)
	return hex.EncodeToString(h.Sum(nil))
}

func enabledBaselineModel(models []ModelConfig) ModelConfig {
	var enabled []ModelConfig
	for _, m := range models {
		if m.IsEnabled() {
			enabled = append(enabled, m)
		}
	}
	if len(enabled) == 0 {
		return highestTierModel(models)
	}
	return highestTierModel(enabled)
}

func buildFailoverOrder(primary ModelConfig, pool []ModelConfig, maxAttempts int) []ModelConfig {
	order := []ModelConfig{primary}
	rest := make([]ModelConfig, 0, len(pool))
	for _, m := range pool {
		if m.ID != primary.ID {
			rest = append(rest, m)
		}
	}
	sort.Slice(rest, func(i, j int) bool {
		if rest[i].TierRank() != rest[j].TierRank() {
			return rest[i].TierRank() > rest[j].TierRank()
		}
		return rest[i].InputCostPer1M < rest[j].InputCostPer1M
	})
	order = append(order, rest...)
	if maxAttempts > 0 && len(order) > maxAttempts {
		return order[:maxAttempts]
	}
	return order
}

func findModel(pool []ModelConfig, id string) (ModelConfig, bool) {
	for _, m := range pool {
		if m.ID == id {
			return m, true
		}
	}
	return ModelConfig{}, false
}

func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500 || status == 0
}

func setHeaderMap(h http.Header, dec Decision, savedUSD float64) {
	h.Set("X-Router-Model", dec.ModelID)
	h.Set("X-Router-Tier", dec.Tier)
	h.Set("X-Router-Reason", dec.Reason)
	if dec.CachePinned {
		h.Set("X-Router-Cache-Pinned", "true")
	} else {
		h.Set("X-Router-Cache-Pinned", "false")
	}
	h.Set("X-Router-Estimated-Savings-USD", fmt.Sprintf("%.6f", savedUSD))
}

func setRouterHeaders(w http.ResponseWriter, dec Decision, savedUSD float64) {
	setHeaderMap(w.Header(), dec, savedUSD)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
