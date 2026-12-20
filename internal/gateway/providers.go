package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ChatResponse is the normalized OpenAI-compatible /v1/chat/completions response.
type ChatResponse struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []ChatChoice `json:"choices"`
	Usage   ChatUsage    `json:"usage"`
}

type ChatChoice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

type ChatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

var forwardedCorrelationHeaders = []string{
	"X-Agent-ID",
	"X-Session-ID",
	"X-Parent-Session-ID",
	"traceparent",
}

// ProviderClient dispatches normalized ChatRequests to OpenAI, OpenAI-compat
// (vLLM/Ollama/Bedrock-compat), Gemini, or Anthropic upstream endpoints.
type ProviderClient struct {
	httpClient *http.Client
}

func NewProviderClient() *ProviderClient {
	return &ProviderClient{
		httpClient: &http.Client{
			Timeout: 0, // Per-request context controls deadline (allows long SSE streams)
			Transport: &http.Transport{
				ResponseHeaderTimeout: 30 * time.Second,
			},
			// Never follow redirects (prevents leaking x-api-key cross-host or spilling off-VPC).
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Dispatch executes a non-streaming request against the selected model.
func (pc *ProviderClient) Dispatch(ctx context.Context, model ModelConfig, req ChatRequest, inboundHdr http.Header, principal *Principal) (*ChatResponse, int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(model.TimeoutSeconds)*time.Second)
	defer cancel()

	apiKey, err := ResolveSecret(model.APIKey)
	if err != nil {
		return nil, 0, fmt.Errorf("api key unavailable for model %q", model.ID)
	}

	if model.Provider == ProviderAnthropic {
		return pc.dispatchAnthropic(reqCtx, model, req, apiKey, inboundHdr, principal)
	}
	return pc.dispatchOpenAICompat(reqCtx, model, req, apiKey, inboundHdr, principal)
}

// DispatchStream forwards a streaming SSE request straight to the upstream and copies chunks live.
func (pc *ProviderClient) DispatchStream(ctx context.Context, w http.ResponseWriter, model ModelConfig, req ChatRequest, inboundHdr http.Header, extraHdr http.Header, principal *Principal) (int, int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(model.TimeoutSeconds)*time.Second)
	defer cancel()

	apiKey, err := ResolveSecret(model.APIKey)
	if err != nil {
		return 0, 0, fmt.Errorf("api key unavailable for model %q", model.ID)
	}

	if model.Provider == ProviderAnthropic {
		return pc.dispatchAnthropicStream(reqCtx, w, model, req, apiKey, inboundHdr, extraHdr, principal)
	}

	outReq := req
	outReq.Model = model.UpstreamModel
	outReq.Stream = true
	body, err := json.Marshal(outReq)
	if err != nil {
		return 0, 0, err
	}

	endpoint := openAICompletionsURL(model.Endpoint)
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	copyCorrelationHeaders(model, inboundHdr, httpReq.Header, principal)

	resp, err := pc.httpClient.Do(httpReq)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, 0, fmt.Errorf("upstream %s returned HTTP %d", model.ID, resp.StatusCode)
	}

	for k, vv := range extraHdr {
		for _, v := range vv {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 4096)
	bytesSent := 0
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			bytesSent += n
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return http.StatusOK, bytesSent, writeErr
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if readErr == io.EOF {
			return http.StatusOK, bytesSent, nil
		}
		if readErr != nil {
			return http.StatusOK, bytesSent, readErr
		}
	}
}

func (pc *ProviderClient) dispatchOpenAICompat(ctx context.Context, model ModelConfig, req ChatRequest, apiKey string, inboundHdr http.Header, principal *Principal) (*ChatResponse, int, error) {
	outReq := req
	outReq.Model = model.UpstreamModel
	outReq.Stream = false
	body, err := json.Marshal(outReq)
	if err != nil {
		return nil, 0, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, openAICompletionsURL(model.Endpoint), bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	copyCorrelationHeaders(model, inboundHdr, httpReq.Header, principal)

	resp, err := pc.httpClient.Do(httpReq)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("upstream %s returned HTTP %d", model.ID, resp.StatusCode)
	}

	var parsed ChatResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("invalid upstream response from %s", model.ID)
	}
	return &parsed, resp.StatusCode, nil
}

func buildAnthropicPayload(model ModelConfig, req ChatRequest, stream bool) (map[string]any, error) {
	var systemParts []string
	var msgs []map[string]any
	for _, m := range req.Messages {
		if strings.EqualFold(m.Role, "system") {
			systemParts = append(systemParts, m.ContentText())
			continue
		}
		if strings.EqualFold(m.Role, "tool") || strings.EqualFold(m.Role, "function") {
			// Preserve tool_result semantics — never downgrade untrusted tool output to role:user prose.
			msgs = append(msgs, map[string]any{
				"role": "user",
				"content": []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": m.ToolCallID,
					"content":     m.ContentText(),
				}},
			})
			continue
		}
		role := strings.ToLower(m.Role)
		if role != "user" && role != "assistant" {
			return nil, fmt.Errorf("unsupported message role %q for anthropic", m.Role)
		}
		msgs = append(msgs, map[string]any{
			"role":    role,
			"content": m.ContentText(),
		})
	}
	maxToks := req.MaxTokens
	if maxToks <= 0 {
		maxToks = 1024
	}
	payload := map[string]any{
		"model":      model.UpstreamModel,
		"max_tokens": maxToks,
		"messages":   msgs,
	}
	if stream {
		payload["stream"] = true
	}
	if len(systemParts) > 0 {
		payload["system"] = strings.Join(systemParts, "\n")
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	return payload, nil
}

func anthropicMessagesURL(endpoint string) string {
	ep := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(ep, "/v1/messages") {
		ep += "/v1/messages"
	}
	return ep
}

func (pc *ProviderClient) dispatchAnthropicStream(ctx context.Context, w http.ResponseWriter, model ModelConfig, req ChatRequest, apiKey string, inboundHdr http.Header, extraHdr http.Header, principal *Principal) (int, int, error) {
	payload, err := buildAnthropicPayload(model, req, true)
	if err != nil {
		return http.StatusBadRequest, 0, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, 0, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, anthropicMessagesURL(model.Endpoint), bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	if apiKey != "" {
		httpReq.Header.Set("x-api-key", apiKey)
	}
	copyCorrelationHeaders(model, inboundHdr, httpReq.Header, principal)

	resp, err := pc.httpClient.Do(httpReq)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, 0, fmt.Errorf("anthropic %s returned HTTP %d", model.ID, resp.StatusCode)
	}

	for k, vv := range extraHdr {
		for _, v := range vv {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	bytesSent := 0
	msgID := "chatcmpl-anthropic"
	sentDone := false
	nowUnix := time.Now().Unix()

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}

		var ev struct {
			Type    string `json:"type"`
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}

		switch ev.Type {
		case "message_start":
			if ev.Message.ID != "" {
				msgID = ev.Message.ID
			}
		case "content_block_delta":
			if ev.Delta.Type == "text_delta" && ev.Delta.Text != "" {
				chunk, _ := json.Marshal(map[string]any{
					"id":      msgID,
					"object":  "chat.completion.chunk",
					"created": nowUnix,
					"model":   model.UpstreamModel,
					"choices": []map[string]any{{
						"index":         0,
						"delta":         map[string]string{"content": ev.Delta.Text},
						"finish_reason": nil,
					}},
				})
				out := "data: " + string(chunk) + "\n\n"
				n, writeErr := w.Write([]byte(out))
				bytesSent += n
				if writeErr != nil {
					return http.StatusOK, bytesSent, writeErr
				}
				if canFlush {
					flusher.Flush()
				}
			}
		case "message_stop":
			n, writeErr := w.Write([]byte("data: [DONE]\n\n"))
			bytesSent += n
			sentDone = true
			if canFlush {
				flusher.Flush()
			}
			if writeErr != nil {
				return http.StatusOK, bytesSent, writeErr
			}
		}
	}

	if !sentDone {
		n, _ := w.Write([]byte("data: [DONE]\n\n"))
		bytesSent += n
		if canFlush {
			flusher.Flush()
		}
	}
	return http.StatusOK, bytesSent, sc.Err()
}

func (pc *ProviderClient) dispatchAnthropic(ctx context.Context, model ModelConfig, req ChatRequest, apiKey string, inboundHdr http.Header, principal *Principal) (*ChatResponse, int, error) {
	payload, err := buildAnthropicPayload(model, req, false)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, anthropicMessagesURL(model.Endpoint), bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	if apiKey != "" {
		httpReq.Header.Set("x-api-key", apiKey)
	}
	copyCorrelationHeaders(model, inboundHdr, httpReq.Header, principal)

	resp, err := pc.httpClient.Do(httpReq)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("anthropic %s returned HTTP %d", model.ID, resp.StatusCode)
	}

	var anthResp struct {
		ID         string `json:"id"`
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBytes, &anthResp); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("decode anthropic response: %w", err)
	}

	var textOut strings.Builder
	for _, blk := range anthResp.Content {
		if blk.Type == "text" {
			textOut.WriteString(blk.Text)
		}
	}
	rawContent, _ := json.Marshal(textOut.String())
	return &ChatResponse{
		ID:      anthResp.ID,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   anthResp.Model,
		Choices: []ChatChoice{{
			Index: 0,
			Message: ChatMessage{
				Role:    "assistant",
				Content: rawContent,
			},
			FinishReason: mapAnthropicStopReason(anthResp.StopReason),
		}},
		Usage: ChatUsage{
			PromptTokens:     anthResp.Usage.InputTokens,
			CompletionTokens: anthResp.Usage.OutputTokens,
			TotalTokens:      anthResp.Usage.InputTokens + anthResp.Usage.OutputTokens,
		},
	}, resp.StatusCode, nil
}

func openAICompletionsURL(endpoint string) string {
	ep := strings.TrimRight(endpoint, "/")
	if strings.HasSuffix(ep, "/v1/chat/completions") || strings.HasSuffix(ep, "/chat/completions") {
		return ep
	}
	if strings.HasSuffix(ep, "/v1") {
		return ep + "/chat/completions"
	}
	return ep + "/v1/chat/completions"
}

// copyCorrelationHeaders propagates traceparent always, and sends internal
// identity/session headers only to VPC/ZDR endpoints using verified Principal values.
func copyCorrelationHeaders(model ModelConfig, src, dst http.Header, p *Principal) {
	if dst == nil {
		return
	}
	if src != nil {
		if tp := strings.TrimSpace(src.Get("traceparent")); tp != "" {
			dst.Set("traceparent", tp)
		}
	}
	if model.IsPrivateCompliant() && p != nil {
		if p.AgentID != "" {
			dst.Set("X-Agent-ID", p.AgentID)
		}
		if p.SessionID != "" {
			dst.Set("X-Session-ID", p.SessionID)
		}
		if p.ParentSessionID != "" {
			dst.Set("X-Parent-Session-ID", p.ParentSessionID)
		}
	}
}

func mapAnthropicStopReason(reason string) string {
	switch reason {
	case "end_turn":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		return "stop"
	}
}

func truncateErr(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 256 {
		return s[:256] + "..."
	}
	return s
}
