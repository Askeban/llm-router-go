package gateway

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	ModeEnforce       = "enforce"
	ModeShadowSavings = "shadow_savings"

	TierCheap    = "cheap"
	TierBalanced = "balanced"
	TierFrontier = "frontier"

	StrategyProtocolHeuristic = "protocol_heuristic"
	StrategyCEL               = "cel"
	StrategyWebhook           = "webhook"

	ProviderOpenAI       = "openai"
	ProviderOpenAICompat = "openai-compat"
	ProviderAnthropic    = "anthropic"
	ProviderGemini       = "gemini"

	DefaultListen               = ":8090"
	DefaultMaxBodyBytes         = int64(10 * 1024 * 1024)
	DefaultMinConfidence        = 0.55
	DefaultCacheTTLSeconds      = 300
	DefaultCacheMarginUSD       = 0.0005
	DefaultWebhookTimeoutMS     = 15
	DefaultMaxCascadesPerSess   = 2
	DefaultExactCacheMaxEntries = 1024
	DefaultExactCacheTTLSeconds = 300
)

// Config is the top-level YAML configuration for llm-router.
type Config struct {
	Listen       string           `yaml:"listen"`
	Mode         string           `yaml:"mode"` // "enforce" (default) | "shadow_savings"
	MaxBodyBytes int64            `yaml:"max_body_bytes"`
	Auth         AuthConfig       `yaml:"auth"`
	Routing      RoutingConfig    `yaml:"routing"`
	Budgets      BudgetConfig     `yaml:"budgets"`
	ExactCache   ExactCacheConfig `yaml:"exact_cache"`
	Models       []ModelConfig    `yaml:"models"`
}

// AuthConfig configures Taintwall-compatible gw_tok.<jwt> verification.
type AuthConfig struct {
	RequireGwTokForTaint bool              `yaml:"require_gwtok_for_taint"`
	Issuer               string            `yaml:"issuer"`
	Audience             string            `yaml:"audience"`
	Ed25519PublicKeys    map[string]string `yaml:"ed25519_public_keys"`
	ECDSAP256PublicKeys  map[string]string `yaml:"ecdsa_p256_public_keys"`
}

// RoutingConfig configures the pluggable routing engine.
type RoutingConfig struct {
	Strategy              string        `yaml:"strategy"` // "protocol_heuristic" | "cel" | "webhook"
	DefaultPriority       string        `yaml:"default_priority"`
	MinConfidence         float64       `yaml:"min_confidence"`
	CacheMarginUSD        float64       `yaml:"cache_margin_usd"`
	CacheTTLSeconds       int           `yaml:"cache_ttl_seconds"`
	CacheMaxSessions      int           `yaml:"cache_max_sessions"`
	StandaloneToolFloor   int           `yaml:"standalone_tool_floor"` // min robustness_tier when role:tool present w/o gw_tok
	EnableCascade         bool          `yaml:"enable_cascade"`
	MaxCascadesPerSession int           `yaml:"max_cascades_per_session"`
	WebhookURL            string        `yaml:"webhook_url"`
	WebhookTimeoutMS      int           `yaml:"webhook_timeout_ms"`
	CELRules              []CELRuleSpec `yaml:"cel_rules"`
}

// CELRuleSpec declares an ordered CEL routing rule. First match wins.
type CELRuleSpec struct {
	ID          string `yaml:"id"`
	When        string `yaml:"when"`
	TargetModel string `yaml:"target_model,omitempty"`
	TargetTier  string `yaml:"target_tier,omitempty"`
}

// BudgetConfig defines per-agent and per-session spend/token limits.
type BudgetConfig struct {
	DefaultMaxUSD    float64            `yaml:"default_max_usd"`
	DefaultMaxTokens int                `yaml:"default_max_tokens"`
	AgentLimits      map[string]float64 `yaml:"agent_limits"` // agent_id -> max USD
}

// ExactCacheConfig controls tenant-partitioned exact prompt hash caching (clean turns only).
type ExactCacheConfig struct {
	Enabled    bool `yaml:"enabled"`
	MaxEntries int  `yaml:"max_entries"`
	TTLSeconds int  `yaml:"ttl_seconds"`
}

// ModelConfig describes one upstream model candidate in the routing pool.
type ModelConfig struct {
	ID                   string  `yaml:"id"`
	Provider             string  `yaml:"provider"`       // "openai" | "anthropic" | "gemini" | "openai-compat"
	Endpoint             string  `yaml:"endpoint"`       // base URL, e.g. https://api.openai.com
	UpstreamModel        string  `yaml:"upstream_model"` // model sent to provider
	APIKey               string  `yaml:"api_key"`        // env://VAR | file:///path | ${VAR} | raw
	Tier                 string  `yaml:"tier"`           // "cheap" | "balanced" | "frontier"
	RobustnessTier       int     `yaml:"robustness_tier"`
	ZDR                  bool    `yaml:"zdr"` // Zero Data Retention compliant
	VPC                  bool    `yaml:"vpc"` // Private VPC / on-prem / sovereign endpoint
	InputCostPer1M       float64 `yaml:"input_cost_per_1m"`
	CachedInputCostPer1M float64 `yaml:"cached_input_cost_per_1m"`
	OutputCostPer1M      float64 `yaml:"output_cost_per_1m"`
	MaxContextTokens     int     `yaml:"max_context_tokens"`
	TimeoutSeconds       int     `yaml:"timeout_seconds"`
	Enabled              *bool   `yaml:"enabled,omitempty"`
}

func (m ModelConfig) IsEnabled() bool {
	return m.Enabled == nil || *m.Enabled
}

func (m ModelConfig) IsPrivateCompliant() bool {
	return m.VPC || m.ZDR
}

func (m ModelConfig) TierRank() int {
	switch strings.ToLower(m.Tier) {
	case TierCheap:
		return 1
	case TierBalanced:
		return 2
	case TierFrontier:
		return 3
	default:
		return 2
	}
}

func (m ModelConfig) EstimateInputCost(tokens int, cached bool) float64 {
	rate := m.InputCostPer1M
	if cached && m.CachedInputCostPer1M > 0 {
		rate = m.CachedInputCostPer1M
	}
	return (float64(tokens) / 1_000_000.0) * rate
}

func (m ModelConfig) EstimateTotalCost(inToks, outToks int, cached bool) float64 {
	return m.EstimateInputCost(inToks, cached) + (float64(outToks)/1_000_000.0)*m.OutputCostPer1M
}

// LoadConfig reads and validates a YAML router config file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) ApplyDefaults() {
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = DefaultListen
	}
	if strings.TrimSpace(c.Mode) == "" {
		c.Mode = ModeEnforce
	}
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if strings.TrimSpace(c.Routing.Strategy) == "" {
		c.Routing.Strategy = StrategyProtocolHeuristic
	}
	if strings.TrimSpace(c.Routing.DefaultPriority) == "" {
		c.Routing.DefaultPriority = "balanced"
	}
	if c.Routing.MinConfidence <= 0 {
		c.Routing.MinConfidence = DefaultMinConfidence
	}
	if c.Routing.CacheMarginUSD <= 0 {
		c.Routing.CacheMarginUSD = DefaultCacheMarginUSD
	}
	if c.Routing.CacheTTLSeconds <= 0 {
		c.Routing.CacheTTLSeconds = DefaultCacheTTLSeconds
	}
	if c.Routing.CacheMaxSessions <= 0 {
		c.Routing.CacheMaxSessions = 4096
	}
	if c.Routing.StandaloneToolFloor <= 0 {
		c.Routing.StandaloneToolFloor = 2
	}
	if c.Routing.MaxCascadesPerSession <= 0 {
		c.Routing.MaxCascadesPerSession = DefaultMaxCascadesPerSess
	}
	if c.Routing.WebhookTimeoutMS <= 0 {
		c.Routing.WebhookTimeoutMS = DefaultWebhookTimeoutMS
	}
	if c.ExactCache.MaxEntries <= 0 {
		c.ExactCache.MaxEntries = DefaultExactCacheMaxEntries
	}
	if c.ExactCache.TTLSeconds <= 0 {
		c.ExactCache.TTLSeconds = DefaultExactCacheTTLSeconds
	}
	for i := range c.Models {
		if c.Models[i].UpstreamModel == "" {
			c.Models[i].UpstreamModel = c.Models[i].ID
		}
		if c.Models[i].Tier == "" {
			c.Models[i].Tier = TierBalanced
		}
		if c.Models[i].RobustnessTier <= 0 {
			c.Models[i].RobustnessTier = c.Models[i].TierRank()
		}
		if c.Models[i].CachedInputCostPer1M == 0 && c.Models[i].InputCostPer1M > 0 {
			c.Models[i].CachedInputCostPer1M = c.Models[i].InputCostPer1M * 0.1
		}
		if c.Models[i].TimeoutSeconds <= 0 {
			c.Models[i].TimeoutSeconds = 30
		}
		if c.Models[i].MaxContextTokens <= 0 {
			c.Models[i].MaxContextTokens = 128000
		}
	}
}

func (c *Config) Validate() error {
	if c.Mode != ModeEnforce && c.Mode != ModeShadowSavings {
		return fmt.Errorf("invalid mode %q (must be enforce or shadow_savings)", c.Mode)
	}
	switch c.Routing.Strategy {
	case StrategyProtocolHeuristic, StrategyCEL, StrategyWebhook:
	default:
		return fmt.Errorf("invalid routing.strategy %q", c.Routing.Strategy)
	}
	if c.Routing.Strategy == StrategyWebhook && strings.TrimSpace(c.Routing.WebhookURL) == "" {
		return errors.New("routing.strategy=webhook requires routing.webhook_url")
	}
	if c.Routing.MinConfidence > 1.0 || c.Routing.MinConfidence < 0 {
		return errors.New("routing.min_confidence must be between 0 and 1")
	}
	if c.Budgets.DefaultMaxUSD < 0 || c.Budgets.DefaultMaxTokens < 0 {
		return errors.New("budgets limits must be non-negative")
	}
	if len(c.Models) == 0 {
		return errors.New("at least one model must be configured in models[]")
	}
	for i, r := range c.Routing.CELRules {
		if r.TargetTier != "" && !isValidTier(r.TargetTier) {
			return fmt.Errorf("routing.cel_rules[%d].target_tier %q invalid (cheap|balanced|frontier)", i, r.TargetTier)
		}
	}
	seen := make(map[string]bool, len(c.Models))
	enabledCount := 0
	for i, m := range c.Models {
		if strings.TrimSpace(m.ID) == "" {
			return fmt.Errorf("models[%d].id is required", i)
		}
		if seen[m.ID] {
			return fmt.Errorf("duplicate model id %q", m.ID)
		}
		seen[m.ID] = true
		if !isValidTier(m.Tier) {
			return fmt.Errorf("models[%q].tier %q invalid (cheap|balanced|frontier)", m.ID, m.Tier)
		}
		switch m.Provider {
		case ProviderOpenAI, ProviderOpenAICompat, ProviderAnthropic, ProviderGemini:
		default:
			return fmt.Errorf("models[%q].provider %q unsupported (openai|openai-compat|anthropic|gemini)", m.ID, m.Provider)
		}
		if !strings.HasPrefix(m.Endpoint, "http://") && !strings.HasPrefix(m.Endpoint, "https://") {
			return fmt.Errorf("models[%q].endpoint must start with http:// or https://", m.ID)
		}
		if m.InputCostPer1M < 0 || m.CachedInputCostPer1M < 0 || m.OutputCostPer1M < 0 {
			return fmt.Errorf("models[%q] costs must be non-negative", m.ID)
		}
		if m.IsEnabled() {
			enabledCount++
		}
	}
	if enabledCount == 0 {
		return errors.New("at least one enabled model is required")
	}
	return nil
}

func isValidTier(tier string) bool {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case TierCheap, TierBalanced, TierFrontier:
		return true
	default:
		return false
	}
}

func (c *Config) CacheTTL() time.Duration {
	return time.Duration(c.Routing.CacheTTLSeconds) * time.Second
}

func (c *Config) ExactCacheTTL() time.Duration {
	return time.Duration(c.ExactCache.TTLSeconds) * time.Second
}

// ResolveSecret resolves env://VAR, file:///path, or ${VAR} references.
func ResolveSecret(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "env://") {
		return strings.TrimSpace(os.Getenv(strings.TrimPrefix(s, "env://"))), nil
	}
	if strings.HasPrefix(s, "file://") {
		p := strings.TrimPrefix(s, "file://")
		b, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("read secret file %q: %w", p, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return os.ExpandEnv(s), nil
}
