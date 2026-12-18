package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/routatic/proxy/internal/config"
	"github.com/routatic/proxy/pkg/types"
)

func TestAIMLAPIKeys_UsesProviderKey(t *testing.T) {
	cfg := &config.Config{
		APIKey:  "global-key",
		AIMLAPI: config.AIMLAPIConfig{APIKey: "aimlapi-specific-key"},
	}
	c := NewOpenCodeClient(config.NewAtomicConfig(cfg, ""), nil)

	got := c.getProviderAPIKeys(config.ModelConfig{Provider: ProviderAIMLAPI, ModelID: "openai/gpt-5.4-mini"})
	if len(got) != 1 || got[0] != "aimlapi-specific-key" {
		t.Errorf("getProviderAPIKeys() = %v, want [aimlapi-specific-key]", got)
	}
}

// Keys meant for OpenCode (global api_key or opencode_go) must never be sent
// to api.aimlapi.com.
func TestAIMLAPIKeys_NoFallbackToOtherProviderKeys(t *testing.T) {
	cfg := &config.Config{
		APIKey:     "global-key",
		APIKeys:    []string{"global-key-1", "global-key-2"},
		OpenCodeGo: config.OpenCodeGoConfig{APIKey: "go-key"},
		OpenRouter: config.OpenRouterConfig{APIKey: "openrouter-key"},
		AIMLAPI:    config.AIMLAPIConfig{BaseURL: "https://api.aimlapi.com/v1/chat/completions"},
	}
	c := NewOpenCodeClient(config.NewAtomicConfig(cfg, ""), nil)
	model := config.ModelConfig{Provider: ProviderAIMLAPI, ModelID: "openai/gpt-5.4-mini"}

	if got := c.getProviderAPIKeys(model); len(got) != 0 {
		t.Errorf("getProviderAPIKeys() = %v, want no keys", got)
	}
	if ep := c.getEndpoint(model.ModelID, model); ep.APIKey != "" {
		t.Errorf("getEndpoint APIKey = %q, want empty", ep.APIKey)
	}
}

func TestAIMLAPIEndpoint(t *testing.T) {
	cfg := &config.Config{
		OpenCodeGo: config.OpenCodeGoConfig{BaseURL: "https://opencode.ai/zen/go/v1/chat/completions"},
		AIMLAPI: config.AIMLAPIConfig{
			BaseURL: "https://api.aimlapi.com/v1/chat/completions",
			APIKey:  "aimlapi-key",
		},
	}
	c := NewOpenCodeClient(config.NewAtomicConfig(cfg, ""), nil)

	model := config.ModelConfig{Provider: ProviderAIMLAPI, ModelID: "anthropic/claude-sonnet-5.5"}
	ep := c.getEndpoint(model.ModelID, model)
	if ep.BaseURL != cfg.AIMLAPI.BaseURL {
		t.Errorf("getEndpoint BaseURL = %q, want %q", ep.BaseURL, cfg.AIMLAPI.BaseURL)
	}
	if ep.APIKey != "aimlapi-key" {
		t.Errorf("getEndpoint APIKey = %q, want %q", ep.APIKey, "aimlapi-key")
	}
}

func TestAIMLAPITimeout(t *testing.T) {
	cfg := &config.Config{
		AIMLAPI: config.AIMLAPIConfig{
			TimeoutMs:          120000,
			StreamTimeoutMs:    180000,
			StreamingTimeoutMs: 240000,
		},
	}
	c := NewOpenCodeClient(config.NewAtomicConfig(cfg, ""), nil)
	model := config.ModelConfig{Provider: ProviderAIMLAPI, ModelID: "openai/gpt-5.4-mini"}

	if got := c.RequestTimeout(model); got != 120*time.Second {
		t.Errorf("RequestTimeout() = %v, want 120s", got)
	}
	if got := c.StreamingTimeout(model); got != 240*time.Second {
		t.Errorf("StreamingTimeout() = %v, want 240s", got)
	}
	if got := c.StreamIdleTimeout(model); got != 180*time.Second {
		t.Errorf("StreamIdleTimeout() = %v, want 180s", got)
	}
}

func TestAIMLAPIProviderKeyCount(t *testing.T) {
	cfg := &config.Config{
		APIKeys: []string{"g1", "g2", "g3"},
		AIMLAPI: config.AIMLAPIConfig{APIKeys: []string{"a1", "a2"}},
	}
	if got := ProviderKeyCount(config.NewAtomicConfig(cfg, ""), ProviderAIMLAPI); got != 2 {
		t.Errorf("ProviderKeyCount(aimlapi) = %d, want 2", got)
	}
}

func TestAIMLAPIChatCompletion_SendsOnlyBearerKey(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-1","object":"chat.completion","created":1,"model":"openai/gpt-5.4-mini","choices":[],"usage":{}}`))
	}))
	defer server.Close()

	cfg := &config.Config{
		APIKey:  "global-key",
		AIMLAPI: config.AIMLAPIConfig{BaseURL: server.URL, APIKey: "aimlapi-key"},
	}
	c := NewOpenCodeClient(config.NewAtomicConfig(cfg, ""), nil)
	model := config.ModelConfig{Provider: ProviderAIMLAPI, ModelID: "openai/gpt-5.4-mini"}
	req := &types.ChatCompletionRequest{Model: model.ModelID, Messages: []types.ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}}}

	if _, err := c.ChatCompletionNonStreaming(context.Background(), model.ModelID, req, model); err != nil {
		t.Fatalf("ChatCompletionNonStreaming() error = %v", err)
	}
	if v := got.Get("Authorization"); v != "Bearer aimlapi-key" {
		t.Errorf("Authorization = %q, want %q", v, "Bearer aimlapi-key")
	}
	for _, h := range []string{"x-api-key", "HTTP-Referer", "X-OpenRouter-Title", "X-OpenRouter-Categories", "X-AIMLAPI-Source"} {
		if v := got.Get(h); v != "" {
			t.Errorf("header %s = %q, want unset", h, v)
		}
	}
}

// A redirect from the AI/ML API endpoint to a different host must not carry
// the API key along.
func TestAIMLAPIChatCompletion_KeyNotForwardedOnCrossHostRedirect(t *testing.T) {
	var foreignAuth string
	foreignHit := false
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHit = true
		foreignAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-1","object":"chat.completion","created":1,"model":"m","choices":[],"usage":{}}`))
	}))
	defer foreign.Close()

	// Same listener, different host name: 127.0.0.1 -> localhost.
	fu, _ := url.Parse(foreign.URL)
	foreignURL := "http://localhost:" + fu.Port() + "/v1/chat/completions"

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, foreignURL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	cfg := &config.Config{AIMLAPI: config.AIMLAPIConfig{BaseURL: origin.URL, APIKey: "aimlapi-key"}}
	c := NewOpenCodeClient(config.NewAtomicConfig(cfg, ""), nil)
	model := config.ModelConfig{Provider: ProviderAIMLAPI, ModelID: "openai/gpt-5.4-mini"}
	req := &types.ChatCompletionRequest{Model: model.ModelID, Messages: []types.ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}}}

	_, _ = c.ChatCompletionNonStreaming(context.Background(), model.ModelID, req, model)
	if !foreignHit {
		t.Skip("redirect target not reachable via localhost in this environment")
	}
	if foreignAuth != "" {
		t.Errorf("Authorization forwarded to foreign host: %q", foreignAuth)
	}
}
