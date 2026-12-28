// Package client manages upstream API client connections.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/routatic/proxy/internal/config"
	"github.com/routatic/proxy/internal/core"
	"github.com/routatic/proxy/internal/debug"
	"github.com/routatic/proxy/internal/models"
	"github.com/routatic/proxy/pkg/types"
)

// extractRequestID converts a context value to a string request ID.
func extractRequestID(v interface{}) string {
	if v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// teeReadCloser wraps an io.ReadCloser with a TeeReader for capturing response data.
type teeReadCloser struct {
	io.ReadCloser
	r io.Reader
}

func (t *teeReadCloser) Read(p []byte) (n int, err error) {
	return t.r.Read(p)
}

// Provider constants identify the upstream API that handles a model's request.
// These are used throughout the codebase for endpoint selection, timeout
// configuration, and provider-specific error handling (e.g., auth error
// short-circuit logic).
// The canonical names live in the config package, which is the lowest layer
// that knows every provider; these are aliases so call sites keep using
// client.Provider*.
const (
	ProviderOpenCodeGo    = config.ProviderOpenCodeGo
	ProviderOpenCodeZen   = config.ProviderOpenCodeZen
	ProviderAWSBedrock    = config.ProviderAWSBedrock
	ProviderOpenRouter    = config.ProviderOpenRouter
	ProviderTrustedRouter = config.ProviderTrustedRouter
)

const (
	routaticUserAgent    = "routatic-proxy"
	openRouterReferer    = "https://github.com/routatic/proxy"
	openRouterTitle      = "routatic-proxy"
	openRouterCategories = "cli-agent"
	trustedRouterTitle   = "routatic-proxy"
)

// APIError represents an HTTP API error returned by an upstream provider.
// Callers should use errors.As to check for this type and inspect StatusCode
// for classification (4xx non-retryable, 5xx retryable, etc.).
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("API error %d: %s", e.StatusCode, e.Body)
}

// OpenCodeClient handles communication with OpenCode Go and Zen APIs.
type OpenCodeClient struct {
	atomic        *config.AtomicConfig
	httpClient    *http.Client
	keyCounter    atomic.Uint64
	captureLogger *debug.CaptureLogger
}

// nextAPIKey returns the next API key in round-robin order from the given key pool.
// The caller provides keys from a single config read so baseURL and apiKey
// always come from the same snapshot.
func (c *OpenCodeClient) nextAPIKey(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	n := uint64(len(keys))
	old := c.keyCounter.Add(1)
	return keys[(old-1)%n]
}

// getProviderAPIKeys returns the API keys for a specific provider.
// It checks provider-specific keys first, then falls back to global keys for backward compatibility.
// TrustedRouter never falls back: the global key belongs to another service.
func (c *OpenCodeClient) getProviderAPIKeys(modelConfig config.ModelConfig) []string {
	cfg := c.atomic.Get()

	switch {
	case IsBedrock(modelConfig):
		if keys := cfg.AWSBedrock.EffectiveAPIKeys(); len(keys) > 0 {
			return keys
		}
	case IsZen(modelConfig):
		if keys := cfg.OpenCodeZen.EffectiveAPIKeys(); len(keys) > 0 {
			return keys
		}
	case IsOpenRouter(modelConfig):
		if keys := cfg.OpenRouter.EffectiveAPIKeys(); len(keys) > 0 {
			return keys
		}
	case IsTrustedRouter(modelConfig):
		return cfg.TrustedRouter.EffectiveAPIKeys()
	default:
		if keys := cfg.OpenCodeGo.EffectiveAPIKeys(); len(keys) > 0 {
			return keys
		}
	}

	// Fallback to global keys for backward compatibility
	return cfg.EffectiveAPIKeys()
}

// ProviderKeyCount returns the number of API keys configured for a provider.
// This is used to determine whether auth errors should short-circuit the fallback
// chain (single key) or continue trying other models (multiple keys).
func ProviderKeyCount(atomicCfg *config.AtomicConfig, provider string) int {
	if atomicCfg == nil {
		return 1 // Default to single-key behavior
	}
	cfg := atomicCfg.Get()

	var keys []string
	switch provider {
	case ProviderOpenCodeGo:
		keys = cfg.OpenCodeGo.EffectiveAPIKeys()
	case ProviderOpenCodeZen:
		keys = cfg.OpenCodeZen.EffectiveAPIKeys()
	case ProviderAWSBedrock:
		keys = cfg.AWSBedrock.EffectiveAPIKeys()
	case ProviderOpenRouter:
		keys = cfg.OpenRouter.EffectiveAPIKeys()
	case ProviderTrustedRouter:
		keys = cfg.TrustedRouter.EffectiveAPIKeys()
	default:
		// Unknown provider - default to global keys
		keys = cfg.EffectiveAPIKeys()
	}

	if len(keys) == 0 {
		return 1 // Default to single-key behavior
	}
	return len(keys)
}

// NewOpenCodeClient creates a client for sending requests to OpenCode Go,
// OpenCode Zen, or AWS Bedrock endpoints. The client handles connection
// pooling, API key rotation (round-robin across multiple keys when configured),
// and request/response capture for debugging. Pass a non-nil captureLogger
// to enable upstream traffic logging.
func NewOpenCodeClient(atomic *config.AtomicConfig, captureLogger *debug.CaptureLogger) *OpenCodeClient {
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
		MaxConnsPerHost:     50,
		DisableKeepAlives:   false,
		Proxy:               http.ProxyFromEnvironment,
	}

	return &OpenCodeClient{
		atomic: atomic,
		httpClient: &http.Client{
			Transport: transport,
		},
		captureLogger: captureLogger,
	}
}

// StreamIdleTimeout returns the maximum gap between bytes on an active stream
// for a model. The stream lives as long as data keeps flowing; only an idle
// period longer than this value is treated as a stuck connection and aborted.
// Go provider models use OpenCodeGo.StreamTimeoutMs; Zen models use
// OpenCodeZen.StreamTimeoutMs; Bedrock models use AWSBedrock.StreamTimeoutMs.
// Falls back to 5 minutes if the config is unavailable or the value is zero.
func (c *OpenCodeClient) StreamIdleTimeout(modelConfig config.ModelConfig) time.Duration {
	const fallback = 5 * time.Minute
	if c == nil || c.atomic == nil {
		return fallback
	}
	cfg := c.atomic.Get()
	var ms int
	switch {
	case IsBedrock(modelConfig):
		ms = cfg.AWSBedrock.StreamTimeoutMs
		if ms <= 0 {
			ms = cfg.AWSBedrock.TimeoutMs
		}
	case IsZen(modelConfig):
		ms = cfg.OpenCodeZen.StreamTimeoutMs
		if ms <= 0 {
			ms = cfg.OpenCodeZen.TimeoutMs
		}
	case IsOpenRouter(modelConfig):
		ms = cfg.OpenRouter.StreamTimeoutMs
		if ms <= 0 {
			ms = cfg.OpenRouter.TimeoutMs
		}
	case IsTrustedRouter(modelConfig):
		ms = cfg.TrustedRouter.StreamTimeoutMs
		if ms <= 0 {
			ms = cfg.TrustedRouter.TimeoutMs
		}
	default:
		ms = cfg.OpenCodeGo.StreamTimeoutMs
		if ms <= 0 {
			ms = cfg.OpenCodeGo.TimeoutMs
		}
	}
	if ms <= 0 {
		return fallback
	}
	return time.Duration(ms) * time.Millisecond
}

// RequestTimeout returns the provider timeout for a non-streaming attempt.
func (c *OpenCodeClient) RequestTimeout(model config.ModelConfig) time.Duration {
	if c == nil || c.atomic == nil {
		return 5 * time.Minute
	}
	cfg := c.atomic.Get()
	var timeoutMs int
	switch {
	case IsBedrock(model):
		timeoutMs = cfg.AWSBedrock.TimeoutMs
	case IsZen(model):
		timeoutMs = cfg.OpenCodeZen.TimeoutMs
	case IsOpenRouter(model):
		timeoutMs = cfg.OpenRouter.TimeoutMs
	case IsTrustedRouter(model):
		timeoutMs = cfg.TrustedRouter.TimeoutMs
	default:
		timeoutMs = cfg.OpenCodeGo.TimeoutMs
	}
	if timeoutMs > 0 {
		return time.Duration(timeoutMs) * time.Millisecond
	}
	return 5 * time.Minute
}

// StreamingTimeout returns the provider timeout for a streaming attempt.
func (c *OpenCodeClient) StreamingTimeout(model config.ModelConfig) time.Duration {
	if c == nil || c.atomic == nil {
		return 5 * time.Minute
	}
	cfg := c.atomic.Get()
	var timeoutMs int
	switch {
	case IsBedrock(model):
		timeoutMs = cfg.AWSBedrock.StreamingTimeoutMs
		if timeoutMs <= 0 {
			timeoutMs = cfg.AWSBedrock.TimeoutMs
		}
	case IsZen(model):
		timeoutMs = cfg.OpenCodeZen.StreamingTimeoutMs
		if timeoutMs <= 0 {
			timeoutMs = cfg.OpenCodeZen.TimeoutMs
		}
	case IsOpenRouter(model):
		timeoutMs = cfg.OpenRouter.StreamingTimeoutMs
		if timeoutMs <= 0 {
			timeoutMs = cfg.OpenRouter.TimeoutMs
		}
	case IsTrustedRouter(model):
		timeoutMs = cfg.TrustedRouter.StreamingTimeoutMs
		if timeoutMs <= 0 {
			timeoutMs = cfg.TrustedRouter.TimeoutMs
		}
	default:
		timeoutMs = cfg.OpenCodeGo.StreamingTimeoutMs
		if timeoutMs <= 0 {
			timeoutMs = cfg.OpenCodeGo.TimeoutMs
		}
	}
	if timeoutMs > 0 {
		return time.Duration(timeoutMs) * time.Millisecond
	}
	return 5 * time.Minute
}

// IsAnthropicModel returns true if the model requires the Anthropic endpoint.
// Most Go provider models use the Chat Completions transform path for broader
// compatibility (tool format, message roles, etc.). Exceptions are models whose
// upstream backends don't support the OpenAI Chat Completions format and only
// accept Anthropic Messages format.
//
// Only Zen models use the raw Anthropic endpoint via ClassifyEndpoint.
func IsAnthropicModel(modelID string) bool {
	switch modelID {
	case "minimax-m2.5", "minimax-m2.7", "minimax-m3",
		"qwen3.5-plus", "qwen3.6-plus", "qwen3.7-plus", "qwen3.7-max":
		return true
	default:
		return false
	}
}

// GoWireFormat is the built-in wire-format classification for Go provider
// models, used whenever no `wire_format` override is configured. The Go
// provider only distinguishes Anthropic-native models from Chat Completions;
// the Responses endpoint is opt-in via `wire_format: "responses"`.
//
// Both the provider dispatch and the legacy client resolve Go models through
// this function so they always agree on the endpoint and the body format.
func GoWireFormat(modelID string) core.WireFormat {
	if IsAnthropicModel(modelID) {
		return core.WireFormatAnthropic
	}
	return core.WireFormatOpenAIChat
}

// GoWireFormatFor resolves the effective wire format for a Go provider model,
// giving the per-model `wire_format` override precedence over GoWireFormat.
func GoWireFormatFor(modelConfig config.ModelConfig) core.WireFormat {
	if wf, ok := core.ParseWireFormat(modelConfig.WireFormat); ok && wf != core.WireFormatGemini {
		return wf
	}
	return GoWireFormat(modelConfig.ModelID)
}

// isZenAnthropicModel returns true for models on Zen that use the Anthropic endpoint.
func isZenAnthropicModel(modelID string) bool {
	return models.IsZenAnthropicModel(modelID)
}

// Provider returns the provider string for a model config.
// Normalizes underscores to hyphens so that both "aws_bedrock" and "aws-bedrock"
// resolve to the same canonical form. Defaults to ProviderOpenCodeGo if empty.
func Provider(model config.ModelConfig) string {
	return config.NormalizeProvider(model.Provider)
}

// IsZen returns true if the model uses the OpenCode Zen provider.
func IsZen(model config.ModelConfig) bool {
	return Provider(model) == ProviderOpenCodeZen
}

// IsBedrock returns true if the model uses the AWS Bedrock provider.
func IsBedrock(model config.ModelConfig) bool {
	return Provider(model) == ProviderAWSBedrock
}

// IsOpenRouter returns true if the model uses the OpenRouter provider.
func IsOpenRouter(model config.ModelConfig) bool {
	return Provider(model) == ProviderOpenRouter
}

// IsTrustedRouter returns true if the model uses the TrustedRouter provider.
func IsTrustedRouter(model config.ModelConfig) bool {
	return Provider(model) == ProviderTrustedRouter
}

// setAttributionHeaders names this proxy to the routers that ask for it. Other
// providers receive nothing.
func setAttributionHeaders(req *http.Request, model config.ModelConfig) {
	switch {
	case IsOpenRouter(model):
		setOpenRouterHeaders(req)
	case IsTrustedRouter(model):
		req.Header.Set("User-Agent", routaticUserAgent)
		req.Header.Set("X-Title", trustedRouterTitle)
	}
}

func setOpenRouterHeaders(req *http.Request) {
	req.Header.Set("User-Agent", routaticUserAgent)
	req.Header.Set("HTTP-Referer", openRouterReferer)
	req.Header.Set("X-OpenRouter-Title", openRouterTitle)
	req.Header.Set("X-OpenRouter-Categories", openRouterCategories)
}

// setOpenCodeSessionHeader forwards the OpenCode session ID from ctx to the
// upstream request, but only for OpenCode Go models. Zen, Bedrock,
// OpenRouter, and TrustedRouter do not receive it.
func setOpenCodeSessionHeader(h http.Header, ctx context.Context, modelConfig config.ModelConfig) {
	if config.NormalizeProvider(modelConfig.Provider) != config.ProviderOpenCodeGo {
		return
	}
	core.SetOpenCodeSessionHeader(h, ctx)
}

// EndpointType determines which Zen endpoint format to use.
type EndpointType int

// EndpointType constants select the API format for a given model on Zen.
// The proxy transforms requests to match the target endpoint's expected schema
// (OpenAI Chat Completions, Anthropic Messages, OpenAI Responses, or Gemini).
const (
	EndpointChatCompletions EndpointType = iota // /v1/chat/completions (OpenAI-compatible)
	EndpointAnthropic                           // /v1/messages (Anthropic format)
	EndpointResponses                           // /v1/responses (OpenAI native)
	EndpointGemini                              // /v1/models/{id} (Google Gemini)
)

// ClassifyEndpoint determines the endpoint type for a model on Zen.
// This is Zen-specific: minimax models use chat completions on Zen
// (they use Anthropic only on the Go provider).
func ClassifyEndpoint(modelID string) EndpointType {
	switch {
	case isZenAnthropicModel(modelID):
		return EndpointAnthropic
	case isGeminiModel(modelID):
		return EndpointGemini
	case isResponsesModel(modelID):
		return EndpointResponses
	default:
		return EndpointChatCompletions
	}
}

func isGeminiModel(modelID string) bool {
	return models.IsGeminiModel(modelID)
}

func isResponsesModel(modelID string) bool {
	return models.IsResponsesModel(modelID)
}

// getEndpoint returns the appropriate endpoint config for a model.
func (c *OpenCodeClient) getEndpoint(modelID string, modelConfig config.ModelConfig) endpointConfig {
	cfg := c.atomic.Get()
	apiKey := c.nextAPIKey(c.getProviderAPIKeys(modelConfig))

	if IsBedrock(modelConfig) {
		bedrock := cfg.AWSBedrock
		return endpointConfig{BaseURL: bedrock.BaseURL, APIKey: apiKey}
	}

	if IsZen(modelConfig) {
		zen := cfg.OpenCodeZen
		switch models.ClassifyEndpoint(modelID) {
		case models.EndpointAnthropic:
			return endpointConfig{BaseURL: zen.AnthropicBaseURL, APIKey: apiKey}
		case models.EndpointResponses:
			return endpointConfig{BaseURL: zen.ResponsesBaseURL, APIKey: apiKey}
		case models.EndpointGemini:
			return endpointConfig{BaseURL: zen.GeminiBaseURL + "/" + modelID, APIKey: apiKey}
		default:
			return endpointConfig{BaseURL: zen.BaseURL, APIKey: apiKey}
		}
	}

	if IsOpenRouter(modelConfig) {
		return endpointConfig{BaseURL: cfg.OpenRouter.BaseURL, APIKey: apiKey}
	}

	if IsTrustedRouter(modelConfig) {
		return endpointConfig{BaseURL: cfg.TrustedRouter.BaseURL, APIKey: apiKey}
	}

	// Default: OpenCode Go.
	//
	// Deliberately classifies by model ID only, ignoring modelConfig.WireFormat.
	// getEndpoint is shared by ChatCompletion, ResponsesCompletion and
	// GeminiCompletion, which each marshal a different body type, and it cannot
	// tell which one is asking. The legacy path only ever calls the Responses
	// handlers for Zen models, so honouring a "responses" override here would
	// POST a Chat Completions body to /v1/responses. The Responses endpoint for
	// Go models is served by the provider path (OpenCodeGoProvider.WireFormat).
	switch {
	case models.IsAnthropicModel(modelID):
		return endpointConfig{BaseURL: cfg.OpenCodeGo.AnthropicBaseURL, APIKey: apiKey}
	default:
		return endpointConfig{BaseURL: cfg.OpenCodeGo.BaseURL, APIKey: apiKey}
	}
}

// endpointConfig holds configuration for a specific API endpoint.
type endpointConfig struct {
	BaseURL string
	APIKey  string
}

// ChatCompletion sends a chat completion request.
func (c *OpenCodeClient) ChatCompletion(
	ctx context.Context,
	modelID string,
	req *types.ChatCompletionRequest,
	modelConfig config.ModelConfig,
) (*http.Response, error) {
	endpoint := c.getEndpoint(modelID, modelConfig)

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Capture upstream request before sending
	if c.captureLogger != nil {
		c.captureLogger.CaptureUpstreamRequest(extractRequestID(ctx.Value("requestID")), Provider(modelConfig), body)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.BaseURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	// Anthropic endpoint uses x-api-key; OpenAI endpoint uses Bearer
	if models.IsAnthropicModel(modelID) {
		httpReq.Header.Set("x-api-key", endpoint.APIKey)
	} else {
		httpReq.Header.Set("Authorization", "Bearer "+endpoint.APIKey)
	}
	setAttributionHeaders(httpReq, modelConfig)
	setOpenCodeSessionHeader(httpReq.Header, ctx, modelConfig)

	if req.Stream != nil && *req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(bodyBytes)}
	}

	// Capture upstream response by wrapping the body with a TeeReader
	if c.captureLogger != nil {
		pr, pw := io.Pipe()
		resp.Body = &teeReadCloser{ReadCloser: resp.Body, r: io.TeeReader(resp.Body, pw)}
		// Async copy to capture
		go func() {
			data, _ := io.ReadAll(pr)
			c.captureLogger.CaptureUpstreamResponse(extractRequestID(ctx.Value("requestID")), Provider(modelConfig), data)
		}()
	}

	return resp, nil
}

// ChatCompletionNonStreaming sends a non-streaming request and returns the full parsed response.
func (c *OpenCodeClient) ChatCompletionNonStreaming(
	ctx context.Context,
	modelID string,
	req *types.ChatCompletionRequest,
	modelConfig config.ModelConfig,
) (*types.ChatCompletionResponse, error) {
	streamFalse := false
	req.Stream = &streamFalse

	resp, err := c.ChatCompletion(ctx, modelID, req, modelConfig)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var chatResp types.ChatCompletionResponse
	if err := json.Unmarshal(body, &chatResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return &chatResp, nil
}

// GetStreamingBody returns the response body for streaming consumption.
func (c *OpenCodeClient) GetStreamingBody(
	ctx context.Context,
	modelID string,
	req *types.ChatCompletionRequest,
	modelConfig config.ModelConfig,
) (io.ReadCloser, error) {
	streamTrue := true
	req.Stream = &streamTrue

	resp, err := c.ChatCompletion(ctx, modelID, req, modelConfig)
	if err != nil {
		return nil, err
	}

	return resp.Body, nil
}

// SendAnthropicRequest sends a raw Anthropic-format request.
func (c *OpenCodeClient) SendAnthropicRequest(
	ctx context.Context,
	body []byte,
	stream bool,
	modelConfig config.ModelConfig,
) (*http.Response, error) {
	cfg := c.atomic.Get()
	apiKey := c.nextAPIKey(c.getProviderAPIKeys(modelConfig))

	var baseURL string
	if IsZen(modelConfig) {
		baseURL = cfg.OpenCodeZen.AnthropicBaseURL
	} else {
		baseURL = cfg.OpenCodeGo.AnthropicBaseURL
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("x-api-key", apiKey)
	setOpenCodeSessionHeader(httpReq.Header, ctx, modelConfig)

	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(bodyBytes)}
	}

	return resp, nil
}

// ResponsesCompletion sends a request to the OpenAI Responses endpoint.
func (c *OpenCodeClient) ResponsesCompletion(
	ctx context.Context,
	modelID string,
	req *types.ResponsesRequest,
	modelConfig config.ModelConfig,
) (*http.Response, error) {
	endpoint := c.getEndpoint(modelID, modelConfig)

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Capture upstream request before sending
	if c.captureLogger != nil {
		c.captureLogger.CaptureUpstreamRequest(extractRequestID(ctx.Value("requestID")), Provider(modelConfig), body)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.BaseURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+endpoint.APIKey)
	setAttributionHeaders(httpReq, modelConfig)
	setOpenCodeSessionHeader(httpReq.Header, ctx, modelConfig)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(bodyBytes)}
	}

	// Capture upstream response by wrapping the body with a TeeReader
	if c.captureLogger != nil {
		pr, pw := io.Pipe()
		resp.Body = &teeReadCloser{ReadCloser: resp.Body, r: io.TeeReader(resp.Body, pw)}
		// Async copy to capture
		go func() {
			data, _ := io.ReadAll(pr)
			c.captureLogger.CaptureUpstreamResponse(extractRequestID(ctx.Value("requestID")), Provider(modelConfig), data)
		}()
	}

	return resp, nil
}

// ResponsesCompletionNonStreaming sends a non-streaming Responses request.
func (c *OpenCodeClient) ResponsesCompletionNonStreaming(
	ctx context.Context,
	modelID string,
	req *types.ResponsesRequest,
	modelConfig config.ModelConfig,
) (*types.ResponsesResponse, error) {
	req.Stream = false

	resp, err := c.ResponsesCompletion(ctx, modelID, req, modelConfig)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var responsesResp types.ResponsesResponse
	if err := json.Unmarshal(body, &responsesResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return &responsesResp, nil
}

// GetResponsesStreamingBody returns the response body for Responses streaming.
func (c *OpenCodeClient) GetResponsesStreamingBody(
	ctx context.Context,
	modelID string,
	req *types.ResponsesRequest,
	modelConfig config.ModelConfig,
) (io.ReadCloser, error) {
	req.Stream = true

	resp, err := c.ResponsesCompletion(ctx, modelID, req, modelConfig)
	if err != nil {
		return nil, err
	}

	return resp.Body, nil
}

// GeminiCompletion sends a request to the Gemini endpoint.
func (c *OpenCodeClient) GeminiCompletion(
	ctx context.Context,
	modelID string,
	req *types.GeminiRequest,
	modelConfig config.ModelConfig,
) (*http.Response, error) {
	endpoint := c.getEndpoint(modelID, modelConfig)

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Capture upstream request before sending
	if c.captureLogger != nil {
		c.captureLogger.CaptureUpstreamRequest(extractRequestID(ctx.Value("requestID")), Provider(modelConfig), body)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.BaseURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+endpoint.APIKey)
	setAttributionHeaders(httpReq, modelConfig)
	setOpenCodeSessionHeader(httpReq.Header, ctx, modelConfig)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(bodyBytes)}
	}

	// Capture upstream response by wrapping the body with a TeeReader
	if c.captureLogger != nil {
		pr, pw := io.Pipe()
		resp.Body = &teeReadCloser{ReadCloser: resp.Body, r: io.TeeReader(resp.Body, pw)}
		// Async copy to capture
		go func() {
			data, _ := io.ReadAll(pr)
			c.captureLogger.CaptureUpstreamResponse(extractRequestID(ctx.Value("requestID")), Provider(modelConfig), data)
		}()
	}

	return resp, nil
}

// GeminiCompletionNonStreaming sends a non-streaming Gemini request.
func (c *OpenCodeClient) GeminiCompletionNonStreaming(
	ctx context.Context,
	modelID string,
	req *types.GeminiRequest,
	modelConfig config.ModelConfig,
) (*types.GeminiResponse, error) {
	req.Stream = false

	resp, err := c.GeminiCompletion(ctx, modelID, req, modelConfig)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var geminiResp types.GeminiResponse
	if err := json.Unmarshal(body, &geminiResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return &geminiResp, nil
}

// GetGeminiStreamingBody returns the response body for Gemini streaming.
func (c *OpenCodeClient) GetGeminiStreamingBody(
	ctx context.Context,
	modelID string,
	req *types.GeminiRequest,
	modelConfig config.ModelConfig,
) (io.ReadCloser, error) {
	req.Stream = true

	resp, err := c.GeminiCompletion(ctx, modelID, req, modelConfig)
	if err != nil {
		return nil, err
	}

	return resp.Body, nil
}
