package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"cel.dev/cel-go/cel"

	"github.com/Askeban/llm-router-go/internal/classification"
)

// ChatMessage represents a single OpenAI-compatible message.
type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
}

func (m ChatMessage) ContentText() string {
	if len(m.Content) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(m.Content, &s); err == nil {
		return s
	}
	return string(m.Content)
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ChatRequest is the OpenAI-compatible /v1/chat/completions request payload.
type ChatRequest struct {
	Model          string            `json:"model"`
	Messages       []ChatMessage     `json:"messages"`
	Tools          []json.RawMessage `json:"tools,omitempty"`
	Stream         bool              `json:"stream,omitempty"`
	MaxTokens      int               `json:"max_tokens,omitempty"`
	Temperature    *float64          `json:"temperature,omitempty"`
	ResponseFormat json.RawMessage   `json:"response_format,omitempty"`
}

// RouteReq carries normalized request metadata into a RoutingStrategy.
type RouteReq struct {
	Chat           ChatRequest
	Principal      *Principal
	EstInputTokens int
	ToolCount      int
	TurnCount      int
	HasToolHistory bool
	LastUserPrompt string
	Priority       string // "cost" | "quality" | "balanced"
	ModelHint      string
}

// Decision is returned by a RoutingStrategy.
type Decision struct {
	ModelID      string
	Tier         string
	Confidence   float64
	Reason       string
	CachePinned  bool
	AllowCascade bool
}

// RoutingStrategy is the pluggable interface allowing OSS users to swap or extend
// routing logic (protocol_heuristic, cel, webhook) without forking the gateway.
type RoutingStrategy interface {
	Name() string
	Route(ctx context.Context, req RouteReq, pool []ModelConfig) (Decision, error)
}

// EscalationVerifier inspects a buffered non-streaming response and signals
// whether to escalate to a higher-tier model within the allowed pool.
type EscalationVerifier interface {
	ShouldEscalate(ctx context.Context, req RouteReq, resp *ChatResponse) (bool, string)
}

// BuildRouteReq extracts non-spoofable wire signals from an incoming ChatRequest.
func BuildRouteReq(chat ChatRequest, p *Principal, defaultPriority string) RouteReq {
	totalChars := 0
	hasToolHistory := false
	userPrompts := make([]string, 0, len(chat.Messages))
	lastUser := ""
	for _, m := range chat.Messages {
		text := m.ContentText()
		totalChars += len(text) + len(m.Name)
		for _, tc := range m.ToolCalls {
			totalChars += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
		if strings.EqualFold(m.Role, "tool") || strings.EqualFold(m.Role, "function") || len(m.ToolCalls) > 0 {
			hasToolHistory = true
		}
		if strings.EqualFold(m.Role, "user") && text != "" {
			lastUser = text
			userPrompts = append(userPrompts, text)
		}
	}
	// Avoid trailing "ok" dilution: score over combined recent user turns when multi-turn.
	if len(userPrompts) > 1 {
		combined := strings.Join(userPrompts, "\n")
		if len(combined) > 4000 {
			combined = combined[len(combined)-4000:]
		}
		lastUser = combined
	}
	for _, t := range chat.Tools {
		totalChars += len(t)
	}
	estToks := totalChars / 4
	if estToks < 1 {
		estToks = 1
	}

	priority := defaultPriority
	hint := strings.TrimSpace(chat.Model)
	switch strings.ToLower(hint) {
	case "auto:cost":
		priority = "cost"
	case "auto:quality":
		priority = "quality"
	case "auto:balanced", "auto", "":
		if priority == "" {
			priority = "balanced"
		}
	}
	// Never let auto:cost downgrade tainted or sensitive sessions.
	if p != nil && p.Taint != TaintClean && priority == "cost" {
		priority = "balanced"
	}

	return RouteReq{
		Chat:           chat,
		Principal:      p,
		EstInputTokens: estToks,
		ToolCount:      len(chat.Tools),
		TurnCount:      len(chat.Messages),
		HasToolHistory: hasToolHistory,
		LastUserPrompt: lastUser,
		Priority:       priority,
		ModelHint:      hint,
	}
}

// ProtocolHeuristicStrategy wraps the repo's existing TaskClassifier and augments it
// with non-spoofable wire signals (tools, turn depth, JSON schema, token estimate).
type ProtocolHeuristicStrategy struct {
	classifier    *classification.TaskClassifier
	minConfidence float64
}

func NewProtocolHeuristicStrategy(minConfidence float64) *ProtocolHeuristicStrategy {
	if minConfidence <= 0 {
		minConfidence = DefaultMinConfidence
	}
	return &ProtocolHeuristicStrategy{
		classifier:    classification.NewTaskClassifier(),
		minConfidence: minConfidence,
	}
}

func (s *ProtocolHeuristicStrategy) Name() string { return StrategyProtocolHeuristic }

func isAutoAlias(hint string) bool {
	switch strings.ToLower(strings.TrimSpace(hint)) {
	case "", "auto", "auto:cost", "auto:balanced", "auto:quality":
		return true
	default:
		return false
	}
}

func (s *ProtocolHeuristicStrategy) Route(_ context.Context, req RouteReq, pool []ModelConfig) (Decision, error) {
	if len(pool) == 0 {
		return Decision{}, ErrNoCompliantModel
	}

	// Explicit model request honored only if present in allowed security pool.
	if !isAutoAlias(req.ModelHint) {
		for _, m := range pool {
			if m.ID == req.ModelHint {
				return Decision{
					ModelID:      m.ID,
					Tier:         m.Tier,
					Confidence:   1.0,
					Reason:       "explicit_model",
					AllowCascade: false,
				}, nil
			}
		}
	}

	score := 0.0
	conf := 0.75
	reasons := make([]string, 0, 4)

	// 1. Existing TaskClassifier signal
	cls := s.classifier.ClassifyPrompt(req.LastUserPrompt)
	switch strings.ToLower(cls.Complexity) {
	case "expert":
		score += 3.0
		reasons = append(reasons, "cls:expert")
	case "hard", "complex":
		score += 2.2
		reasons = append(reasons, "cls:hard")
	case "medium":
		score += 1.0
		reasons = append(reasons, "cls:medium")
	default:
		reasons = append(reasons, "cls:simple")
	}
	if cls.Category == "coding" || cls.Category == "math" || cls.Category == "reasoning" {
		score += 1.0
		reasons = append(reasons, "cat:"+cls.Category)
	}
	if cls.Confidence > 0 {
		conf = cls.Confidence
	}

	// 2. Non-spoofable protocol/wire signals
	if req.ToolCount >= 3 {
		score += 1.2
		reasons = append(reasons, fmt.Sprintf("tools:%d", req.ToolCount))
	} else if req.ToolCount > 0 {
		score += 0.4
	}
	if req.HasToolHistory {
		score += 0.6
		reasons = append(reasons, "tool_history")
	}
	if req.TurnCount >= 8 {
		score += 0.7
		reasons = append(reasons, fmt.Sprintf("turns:%d", req.TurnCount))
	}
	if req.EstInputTokens >= 4000 {
		score += 0.8
		reasons = append(reasons, "long_ctx")
	}
	if len(req.Chat.ResponseFormat) > 0 {
		score += 0.4
		reasons = append(reasons, "structured_out")
	}

	// 3. Priority adjustment
	switch req.Priority {
	case "cost":
		score -= 0.75
	case "quality":
		score += 1.0
	}

	// Fail-upward when classifier confidence is below threshold on non-trivial requests
	// (short clean prose with no tools/history safely stays eligible for cheap tier).
	isNonTrivial := req.ToolCount > 0 || req.HasToolHistory || req.EstInputTokens >= 500 || req.TurnCount >= 4
	if conf < s.minConfidence && (isNonTrivial || req.Priority == "quality") {
		best := highestTierModel(pool)
		return Decision{
			ModelID:      best.ID,
			Tier:         best.Tier,
			Confidence:   conf,
			Reason:       "low_conf_fail_upward",
			AllowCascade: false,
		}, nil
	}

	desiredTier := TierCheap
	if score >= 2.8 {
		desiredTier = TierFrontier
	} else if score >= 1.4 {
		desiredTier = TierBalanced
	}

	chosen := pickBestForTier(pool, desiredTier)
	return Decision{
		ModelID:      chosen.ID,
		Tier:         chosen.Tier,
		Confidence:   conf,
		Reason:       strings.Join(reasons, ","),
		AllowCascade: chosen.TierRank() < highestTierModel(pool).TierRank(),
	}, nil
}

// CELStrategy evaluates user-defined CEL expressions over req, taint, and principal.
type CELStrategy struct {
	rules    []compiledRule
	fallback RoutingStrategy
}

type compiledRule struct {
	spec CELRuleSpec
	prg  cel.Program
}

func NewCELStrategy(specs []CELRuleSpec, fallback RoutingStrategy) (*CELStrategy, error) {
	env, err := cel.NewEnv(
		cel.Variable("req", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("taint", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("principal", cel.MapType(cel.StringType, cel.DynType)),
	)
	if err != nil {
		return nil, fmt.Errorf("init CEL routing env: %w", err)
	}
	compiled := make([]compiledRule, 0, len(specs))
	for i, spec := range specs {
		if spec.ID == "" {
			spec.ID = fmt.Sprintf("route_%d", i+1)
		}
		ast, iss := env.Compile(spec.When)
		if iss != nil && iss.Err() != nil {
			return nil, fmt.Errorf("CEL rule %q compile error: %w", spec.ID, iss.Err())
		}
		if ast.OutputType() != cel.BoolType && ast.OutputType() != cel.DynType {
			return nil, fmt.Errorf("CEL rule %q must return bool or dyn, got %v", spec.ID, ast.OutputType())
		}
		prg, err := env.Program(ast, cel.CostLimit(1000))
		if err != nil {
			return nil, fmt.Errorf("CEL rule %q program error: %w", spec.ID, err)
		}
		compiled = append(compiled, compiledRule{spec: spec, prg: prg})
	}
	return &CELStrategy{rules: compiled, fallback: fallback}, nil
}

func (c *CELStrategy) Name() string { return StrategyCEL }

func (c *CELStrategy) Route(ctx context.Context, req RouteReq, pool []ModelConfig) (Decision, error) {
	taint := TaintClean
	agentID, sub := "default", ""
	var roles []string
	if req.Principal != nil {
		taint = req.Principal.Taint
		agentID = req.Principal.AgentID
		sub = req.Principal.Subject
		roles = req.Principal.Roles
	}
	if roles == nil {
		roles = []string{}
	}
	vars := map[string]any{
		"req": map[string]any{
			"token_estimate":   req.EstInputTokens,
			"tool_count":       req.ToolCount,
			"turn_count":       req.TurnCount,
			"has_tool_history": req.HasToolHistory,
			"model_hint":       req.ModelHint,
			"priority":         req.Priority,
		},
		"taint": map[string]any{
			"sensitive": taint.IsSensitive(),
			"tainted":   taint.IsTainted(),
			"state":     taint.String(),
		},
		"principal": map[string]any{
			"agent_id": agentID,
			"subject":  sub,
			"roles":    roles,
		},
	}

	for _, cr := range c.rules {
		out, _, err := cr.prg.Eval(vars)
		if err != nil {
			// Fail upward on CEL runtime error (never silently fall through to a cheaper rule).
			best := highestTierModel(pool)
			return Decision{ModelID: best.ID, Tier: best.Tier, Confidence: 0, Reason: "cel_err_fail_upward"}, nil
		}
		b, ok := out.Value().(bool)
		if !ok || !b {
			continue
		}
		if cr.spec.TargetModel != "" {
			for _, m := range pool {
				if m.ID == cr.spec.TargetModel {
					return Decision{
						ModelID:    m.ID,
						Tier:       m.Tier,
						Confidence: 1.0,
						Reason:     "cel:" + cr.spec.ID,
					}, nil
				}
			}
		}
		if cr.spec.TargetTier != "" {
			chosen := pickBestForTier(pool, cr.spec.TargetTier)
			return Decision{
				ModelID:    chosen.ID,
				Tier:       chosen.Tier,
				Confidence: 1.0,
				Reason:     "cel:" + cr.spec.ID,
			}, nil
		}
	}

	if c.fallback != nil {
		return c.fallback.Route(ctx, req, pool)
	}
	best := highestTierModel(pool)
	return Decision{ModelID: best.ID, Tier: best.Tier, Confidence: 0.5, Reason: "cel_default_fail_upward"}, nil
}

// WebhookStrategy delegates scoring to an external HTTP endpoint (e.g. RouteLLM / vLLM-SR)
// with a tight timeout and fail-upward fallback.
type WebhookStrategy struct {
	url      string
	client   *http.Client
	fallback RoutingStrategy
}

func NewWebhookStrategy(url string, timeoutMS int, fallback RoutingStrategy) *WebhookStrategy {
	if timeoutMS <= 0 {
		timeoutMS = DefaultWebhookTimeoutMS
	}
	return &WebhookStrategy{
		url: url,
		client: &http.Client{
			Timeout: time.Duration(timeoutMS) * time.Millisecond,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		fallback: fallback,
	}
}

func (w *WebhookStrategy) Name() string { return StrategyWebhook }

func (w *WebhookStrategy) Route(ctx context.Context, req RouteReq, pool []ModelConfig) (Decision, error) {
	if len(pool) == 0 {
		return Decision{}, ErrNoCompliantModel
	}
	// Never send sensitive prompts to an external routing webhook.
	if req.Principal != nil && req.Principal.Taint.IsSensitive() {
		best := highestTierModel(pool)
		return Decision{ModelID: best.ID, Tier: best.Tier, Confidence: 0.5, Reason: "webhook_skipped_sensitive_fail_upward"}, nil
	}

	allowedIDs := make([]string, len(pool))
	for i, m := range pool {
		allowedIDs[i] = m.ID
	}
	body, err := json.Marshal(map[string]any{
		"prompt":            req.LastUserPrompt,
		"token_estimate":    req.EstInputTokens,
		"tool_count":        req.ToolCount,
		"turn_count":        req.TurnCount,
		"allowed_model_ids": allowedIDs,
	})
	if err == nil {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(body))
		if err == nil {
			httpReq.Header.Set("Content-Type", "application/json")
			resp, err := w.client.Do(httpReq)
			if err == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var out struct {
						ModelID    string  `json:"model_id"`
						Tier       string  `json:"tier"`
						Confidence float64 `json:"confidence"`
						Reason     string  `json:"reason"`
					}
					if decErr := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&out); decErr == nil {
						if out.ModelID != "" {
							for _, m := range pool {
								if m.ID == out.ModelID {
									reason := "webhook"
									if r := strings.TrimSpace(out.Reason); r != "" && len(r) <= 64 {
										reason = "webhook:" + r
									}
									return Decision{
										ModelID:      m.ID,
										Tier:         m.Tier,
										Confidence:   out.Confidence,
										Reason:       reason,
										AllowCascade: m.TierRank() < highestTierModel(pool).TierRank(),
									}, nil
								}
							}
							// Disallowed model_id returned -> fail upward instead of falling through to tier.
							best := highestTierModel(pool)
							return Decision{ModelID: best.ID, Tier: best.Tier, Confidence: 0.0, Reason: "webhook_disallowed_model_fail_upward"}, nil
						}
						if isValidTier(out.Tier) {
							chosen := pickBestForTier(pool, out.Tier)
							return Decision{ModelID: chosen.ID, Tier: chosen.Tier, Confidence: out.Confidence, Reason: "webhook_tier"}, nil
						}
					}
				}
			}
		}
	}

	// Fail upward on webhook timeout/error/malformed response.
	best := highestTierModel(pool)
	return Decision{ModelID: best.ID, Tier: best.Tier, Confidence: 0.0, Reason: "webhook_fallback_upward"}, nil
}

// DeterministicToolCallVerifier escalates non-streaming responses when a cheaper model
// produces malformed or non-object JSON inside tool_calls[*].function.arguments.
type DeterministicToolCallVerifier struct{}

func (d *DeterministicToolCallVerifier) ShouldEscalate(_ context.Context, _ RouteReq, resp *ChatResponse) (bool, string) {
	if resp == nil || len(resp.Choices) == 0 {
		return true, "empty_response"
	}
	for _, ch := range resp.Choices {
		for _, tc := range ch.Message.ToolCalls {
			args := strings.TrimSpace(tc.Function.Arguments)
			if args == "" {
				continue
			}
			var obj map[string]json.RawMessage
			if err := json.Unmarshal([]byte(args), &obj); err != nil || obj == nil {
				return true, "malformed_tool_call_json"
			}
		}
	}
	return false, ""
}

func cheapestModel(pool []ModelConfig) ModelConfig {
	best := pool[0]
	for _, m := range pool[1:] {
		if m.InputCostPer1M < best.InputCostPer1M {
			best = m
		}
	}
	return best
}

func highestTierModel(pool []ModelConfig) ModelConfig {
	best := pool[0]
	for _, m := range pool[1:] {
		if m.TierRank() > best.TierRank() || (m.TierRank() == best.TierRank() && m.InputCostPer1M > best.InputCostPer1M) {
			best = m
		}
	}
	return best
}

func pickBestForTier(pool []ModelConfig, desiredTier string) ModelConfig {
	desiredRank := (ModelConfig{Tier: desiredTier}).TierRank()
	var exact []ModelConfig
	var higher []ModelConfig
	for _, m := range pool {
		r := m.TierRank()
		if r == desiredRank {
			exact = append(exact, m)
		} else if r > desiredRank {
			higher = append(higher, m)
		}
	}
	if len(exact) > 0 {
		return cheapestModel(exact)
	}
	if len(higher) > 0 {
		// Pick lowest tier above desired, then cheapest in that tier.
		sort.Slice(higher, func(i, j int) bool {
			if higher[i].TierRank() != higher[j].TierRank() {
				return higher[i].TierRank() < higher[j].TierRank()
			}
			return higher[i].InputCostPer1M < higher[j].InputCostPer1M
		})
		return higher[0]
	}
	return highestTierModel(pool)
}

func nextHigherModel(pool []ModelConfig, currentID string) (ModelConfig, error) {
	var cur *ModelConfig
	for i := range pool {
		if pool[i].ID == currentID {
			cur = &pool[i]
			break
		}
	}
	if cur == nil {
		return ModelConfig{}, errors.New("current model not in pool")
	}
	var higher []ModelConfig
	for _, m := range pool {
		if m.ID != cur.ID && m.TierRank() > cur.TierRank() {
			higher = append(higher, m)
		}
	}
	if len(higher) == 0 {
		return ModelConfig{}, errors.New("no higher tier model in allowed pool")
	}
	sort.Slice(higher, func(i, j int) bool {
		if higher[i].TierRank() != higher[j].TierRank() {
			return higher[i].TierRank() < higher[j].TierRank()
		}
		return higher[i].InputCostPer1M < higher[j].InputCostPer1M
	})
	return higher[0], nil
}
