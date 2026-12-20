package gateway

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	GwTokPrefix     = "gw_tok."
	clockSkewWindow = 5 * time.Second
	defaultMaxJTIs  = 10000
	maxGwTokTTL     = 15 * time.Minute
)

var (
	ErrInvalidGwTok      = errors.New("INVALID_GW_TOKEN")
	ErrUnsupportedAlg    = errors.New("UNSUPPORTED_JWT_ALG")
	ErrGwTokExpired      = errors.New("GW_TOKEN_EXPIRED")
	ErrGwTokNotBefore    = errors.New("GW_TOKEN_NOT_YET_VALID")
	ErrGwTokReplayed     = errors.New("GW_TOKEN_JTI_REPLAYED")
	ErrJTICacheFull      = errors.New("GW_TOKEN_JTI_CACHE_FULL")
	ErrNoCompliantModel  = errors.New("NO_COMPLIANT_MODEL_IN_POOL")
	ErrUntrustedTaintHdr = errors.New("UNTRUSTED_TAINT_STATE_HEADER")
)

// TaintState matches Taintwall's 4-state IFC bitmask lattice.
type TaintState uint8

const (
	TaintClean            TaintState = 0
	TaintSensitive        TaintState = 1
	TaintUntrusted        TaintState = 2
	TaintTaintedSensitive TaintState = 3
)

func (t TaintState) IsSensitive() bool { return t&TaintSensitive != 0 }
func (t TaintState) IsTainted() bool   { return t&TaintUntrusted != 0 }

func (t TaintState) String() string {
	switch t {
	case TaintSensitive:
		return "sensitive"
	case TaintUntrusted:
		return "tainted"
	case TaintTaintedSensitive:
		return "tainted+sensitive"
	default:
		return "clean"
	}
}

// ParseTaintState parses X-Taint-State or gw_tok taint claim fail-closed.
// Unknown non-empty values conservatively escalate to TaintedSensitive.
func ParseTaintState(raw string) TaintState {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "clean", "0", "0b00":
		return TaintClean
	case "sensitive", "1", "0b01":
		return TaintSensitive
	case "tainted", "untrusted", "2", "0b10":
		return TaintUntrusted
	case "tainted+sensitive", "sensitive+tainted", "tainted_sensitive", "3", "0b11":
		return TaintTaintedSensitive
	default:
		return TaintTaintedSensitive
	}
}

// Join returns the lattice join (monotonic OR).
func (t TaintState) Join(other TaintState) TaintState {
	return t | other
}

// Principal holds verified caller identity & taint context.
type Principal struct {
	Subject         string
	AgentID         string
	SessionID       string
	ParentSessionID string
	Roles           []string
	Scopes          []string
	TokenJTI        string
	Taint           TaintState
	Verified        bool // true only when authenticated by a valid gw_tok
	ExpiresAt       time.Time
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
	Kid string `json:"kid,omitempty"`
}

type gwTokClaims struct {
	Sub     string          `json:"sub"`
	AgentID string          `json:"agent_id,omitempty"`
	Sid     string          `json:"sid"`
	Psid    string          `json:"psid,omitempty"`
	Jti     string          `json:"jti"`
	Iss     string          `json:"iss,omitempty"`
	Aud     json.RawMessage `json:"aud,omitempty"`
	Exp     int64           `json:"exp"`
	Nbf     int64           `json:"nbf,omitempty"`
	Taint   string          `json:"taint,omitempty"`
	Roles   []string        `json:"roles,omitempty"`
	Scopes  []string        `json:"scopes,omitempty"`
}

type jtiEntry struct {
	jti string
	exp int64 // expiresAtUnix including skew window
}

// GwTokVerifier verifies Taintwall Mode B `gw_tok.<jwt>` tokens strictly pinned
// to EdDSA (Ed25519) and ES256 (ECDSA P-256) with a fail-closed bounded jti replay cache.
type GwTokVerifier struct {
	issuer   string
	audience string
	edKeys   map[string]ed25519.PublicKey
	ecKeys   map[string]*ecdsa.PublicKey

	mu       sync.Mutex
	jtiSeen  map[string]int64
	jtiQueue []jtiEntry
	maxJTIs  int
	nowFunc  func() time.Time
}

func NewGwTokVerifier(cfg AuthConfig) (*GwTokVerifier, error) {
	v := &GwTokVerifier{
		issuer:   strings.TrimSpace(cfg.Issuer),
		audience: strings.TrimSpace(cfg.Audience),
		edKeys:   make(map[string]ed25519.PublicKey),
		ecKeys:   make(map[string]*ecdsa.PublicKey),
		jtiSeen:  make(map[string]int64),
		maxJTIs:  defaultMaxJTIs,
		nowFunc:  time.Now,
	}
	for kid, raw := range cfg.Ed25519PublicKeys {
		if err := v.addKeyTyped(kid, raw, "ed25519"); err != nil {
			return nil, fmt.Errorf("auth.ed25519_public_keys[%q]: %w", kid, err)
		}
	}
	for kid, raw := range cfg.ECDSAP256PublicKeys {
		if err := v.addKeyTyped(kid, raw, "ecdsa"); err != nil {
			return nil, fmt.Errorf("auth.ecdsa_p256_public_keys[%q]: %w", kid, err)
		}
	}
	return v, nil
}

func (v *GwTokVerifier) AddEd25519Key(kid string, pub ed25519.PublicKey) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.edKeys[kid] = pub
}

func (v *GwTokVerifier) AddKeyFromString(kid, raw string) error {
	return v.addKeyTyped(kid, raw, "")
}

func (v *GwTokVerifier) addKeyTyped(kid, raw, expect string) error {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "-----BEGIN") {
		blk, _ := pem.Decode([]byte(trimmed))
		if blk == nil {
			return fmt.Errorf("invalid PEM key for kid %q", kid)
		}
		pub, err := x509.ParsePKIXPublicKey(blk.Bytes)
		if err != nil {
			return err
		}
		switch k := pub.(type) {
		case ed25519.PublicKey:
			if expect == "ecdsa" {
				return errors.New("expected ECDSA P-256 key, got Ed25519")
			}
			v.AddEd25519Key(kid, k)
			return nil
		case *ecdsa.PublicKey:
			if expect == "ed25519" {
				return errors.New("expected Ed25519 key, got ECDSA")
			}
			if k.Curve != elliptic.P256() {
				return errors.New("ECDSA key must use P-256")
			}
			v.mu.Lock()
			v.ecKeys[kid] = k
			v.mu.Unlock()
			return nil
		default:
			return fmt.Errorf("unsupported key type %T (Ed25519 or P-256 only)", pub)
		}
	}
	if expect == "ecdsa" {
		return errors.New("ECDSA key must be PEM-encoded")
	}
	b, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid base64 raw Ed25519 public key for kid %q", kid)
	}
	v.AddEd25519Key(kid, ed25519.PublicKey(b))
	return nil
}

func (v *GwTokVerifier) Verify(raw string) (*Principal, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, GwTokPrefix) {
		return nil, ErrInvalidGwTok
	}
	tok := strings.TrimPrefix(trimmed, GwTokPrefix)
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, ErrInvalidGwTok
	}

	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, ErrInvalidGwTok
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, ErrInvalidGwTok
	}
	if hdr.Alg != "EdDSA" && hdr.Alg != "ES256" {
		return nil, ErrUnsupportedAlg
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, ErrInvalidGwTok
	}
	signingInput := []byte(parts[0] + "." + parts[1])

	v.mu.Lock()
	edKey, hasEd := v.edKeys[hdr.Kid]
	ecKey, hasEc := v.ecKeys[hdr.Kid]
	v.mu.Unlock()

	switch hdr.Alg {
	case "EdDSA":
		if !hasEd || !ed25519.Verify(edKey, signingInput, sigBytes) {
			return nil, ErrInvalidGwTok
		}
	case "ES256":
		if !hasEc || len(sigBytes) != 64 {
			return nil, ErrInvalidGwTok
		}
		d := sha256.Sum256(signingInput)
		rInt := new(big.Int).SetBytes(sigBytes[:32])
		sInt := new(big.Int).SetBytes(sigBytes[32:])
		if !ecdsa.Verify(ecKey, d[:], rInt, sInt) {
			return nil, ErrInvalidGwTok
		}
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrInvalidGwTok
	}
	var claims gwTokClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, ErrInvalidGwTok
	}

	now := v.nowFunc()
	skewSec := int64(clockSkewWindow / time.Second)
	if claims.Exp == 0 || now.Unix()-skewSec >= claims.Exp {
		return nil, ErrGwTokExpired
	}
	if claims.Exp > now.Add(maxGwTokTTL+clockSkewWindow).Unix() {
		return nil, ErrInvalidGwTok
	}
	if claims.Nbf != 0 && now.Unix()+skewSec < claims.Nbf {
		return nil, ErrGwTokNotBefore
	}
	if v.issuer != "" && claims.Iss != v.issuer {
		return nil, ErrInvalidGwTok
	}
	if v.audience != "" && !matchesAud(claims.Aud, v.audience) {
		return nil, ErrInvalidGwTok
	}
	if strings.TrimSpace(claims.Jti) == "" {
		return nil, ErrInvalidGwTok
	}
	if err := v.recordJTI(claims.Jti, claims.Exp+skewSec, now.Unix()); err != nil {
		return nil, err
	}

	// Derive AgentID strictly from verified token claims (never untrusted X-Agent-ID).
	agentID := strings.TrimSpace(claims.AgentID)
	if agentID == "" {
		agentID = strings.TrimSpace(claims.Sub)
	}
	if agentID == "" {
		agentID = "verified-unknown"
	}

	return &Principal{
		Subject:         claims.Sub,
		AgentID:         agentID,
		SessionID:       strings.TrimSpace(claims.Sid),
		ParentSessionID: strings.TrimSpace(claims.Psid),
		Roles:           claims.Roles,
		Scopes:          claims.Scopes,
		TokenJTI:        claims.Jti,
		Taint:           ParseTaintState(claims.Taint),
		Verified:        true,
		ExpiresAt:       time.Unix(claims.Exp, 0),
	}, nil
}

func matchesAud(raw json.RawMessage, expected string) bool {
	if len(raw) == 0 {
		return false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s == expected
	}
	var arr []string
	if err := json.Unmarshal(raw, &arr); err == nil {
		for _, a := range arr {
			if a == expected {
				return true
			}
		}
	}
	return false
}

// recordJTI prevents replays across the full exp + clockSkewWindow and never evicts unexpired JTIs.
func (v *GwTokVerifier) recordJTI(jti string, effectiveExp, nowUnix int64) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if prevExp, exists := v.jtiSeen[jti]; exists && prevExp >= nowUnix {
		return ErrGwTokReplayed
	}

	// Sweep expired entries first from the front of the queue.
	if len(v.jtiSeen) >= v.maxJTIs {
		newQueue := v.jtiQueue[:0]
		for _, e := range v.jtiQueue {
			if e.exp < nowUnix {
				if cur, ok := v.jtiSeen[e.jti]; ok && cur == e.exp {
					delete(v.jtiSeen, e.jti)
				}
				continue
			}
			newQueue = append(newQueue, e)
		}
		v.jtiQueue = newQueue
	}

	// If cache is still full of live unexpired JTIs, fail closed.
	if len(v.jtiSeen) >= v.maxJTIs {
		return ErrJTICacheFull
	}

	v.jtiSeen[jti] = effectiveExp
	v.jtiQueue = append(v.jtiQueue, jtiEntry{jti: jti, exp: effectiveExp})
	return nil
}

// MintEd25519GwTok mints a Taintwall-compatible `gw_tok.<jwt>` (useful for tests & sidecars).
func MintEd25519GwTok(kid string, priv ed25519.PrivateKey, claims map[string]any) (string, error) {
	hb, err := json.Marshal(jwtHeader{Alg: "EdDSA", Typ: "JWT", Kid: kid})
	if err != nil {
		return "", err
	}
	pb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	in := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(pb)
	sig := ed25519.Sign(priv, []byte(in))
	return GwTokPrefix + in + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ExtractPrincipalAndTaint validates inbound gw_tok (when present or required)
// and resolves the monotonic TaintState from verified token + ALL X-Taint-State header values.
func ExtractPrincipalAndTaint(r *http.Request, verifier *GwTokVerifier, requireGwTokForTaint bool) (*Principal, error) {
	authHeaders := r.Header.Values("Authorization")
	if len(authHeaders) > 1 {
		return nil, ErrInvalidGwTok
	}
	rawAuth := ""
	if len(authHeaders) == 1 {
		rawAuth = strings.TrimSpace(authHeaders[0])
	}
	bearer := ""
	if len(rawAuth) >= 7 && strings.EqualFold(rawAuth[:7], "Bearer ") {
		bearer = strings.TrimSpace(rawAuth[7:])
	}

	// Join ALL X-Taint-State header values monotonically (defeats duplicate-header smuggling).
	taintVals := r.Header.Values("X-Taint-State")
	hasTaintHdr := false
	hdrTaint := TaintClean
	for _, tv := range taintVals {
		if strings.TrimSpace(tv) != "" {
			hasTaintHdr = true
			hdrTaint = hdrTaint.Join(ParseTaintState(tv))
		}
	}

	if strings.HasPrefix(bearer, GwTokPrefix) {
		if verifier == nil {
			return nil, ErrInvalidGwTok
		}
		verified, err := verifier.Verify(bearer)
		if err != nil {
			return nil, err
		}
		// Never overwrite verified AgentID/SessionID/ParentSessionID with untrusted headers.
		if hasTaintHdr {
			verified.Taint = verified.Taint.Join(hdrTaint)
		}
		return verified, nil
	}

	if requireGwTokForTaint {
		if hasTaintHdr {
			return nil, ErrUntrustedTaintHdr
		}
		return nil, ErrInvalidGwTok
	}

	p := &Principal{
		AgentID:         strings.TrimSpace(r.Header.Get("X-Agent-ID")),
		SessionID:       strings.TrimSpace(r.Header.Get("X-Session-ID")),
		ParentSessionID: strings.TrimSpace(r.Header.Get("X-Parent-Session-ID")),
		Taint:           hdrTaint,
	}
	if p.AgentID == "" {
		p.AgentID = "default"
	}
	return p, nil
}

// FilterPoolBySecurity enforces the hard non-overridable security & taint gate.
//   - Sensitive (0b01) => ONLY VPC/ZDR-compliant models.
//   - Tainted (0b10) => RobustnessTier >= 2.
//   - Tainted+Sensitive (0b11) => VPC/ZDR AND RobustnessTier >= 3.
//   - Tool history present with Clean taint => enforces standaloneToolFloor.
func FilterPoolBySecurity(models []ModelConfig, taint TaintState, hasToolHistory bool, _ bool, standaloneToolFloor int) ([]ModelConfig, error) {
	minRobustness := 0
	if taint.IsTainted() {
		if taint.IsSensitive() {
			minRobustness = 3
		} else {
			minRobustness = 2
		}
	} else if hasToolHistory && standaloneToolFloor > minRobustness {
		minRobustness = standaloneToolFloor
	}

	out := make([]ModelConfig, 0, len(models))
	for _, m := range models {
		if !m.IsEnabled() {
			continue
		}
		if taint.IsSensitive() && !m.IsPrivateCompliant() {
			continue
		}
		if m.RobustnessTier < minRobustness {
			continue
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w (taint=%s, min_robustness=%d)", ErrNoCompliantModel, taint.String(), minRobustness)
	}
	return out, nil
}
