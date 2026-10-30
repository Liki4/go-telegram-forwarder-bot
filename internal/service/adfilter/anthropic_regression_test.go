package adfilter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go-telegram-forwarder-bot/internal/config"

	"github.com/anthropics/anthropic-sdk-go"
	"go.uber.org/zap"
)

// --- shared harness ---

func newAnthropicJudgeAt(t *testing.T, handler http.HandlerFunc, maxChars int) (Judge, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	httpClient := &http.Client{Timeout: 5 * time.Second}
	cfg := &config.LLMAdFilterConfig{
		Provider:       "anthropic",
		APIKey:         "test-key",
		BaseURL:        server.URL,
		Model:          "test-model",
		MaxTextChars:   maxChars,
		TimeoutSeconds: 5,
	}
	// Build through newAnthropicJudge so the client config path stays the one
	// under test; the httptest BaseURL replaces the real endpoint.
	judge, err := newAnthropicJudge(cfg, httpClient, zap.NewNop())
	if err != nil {
		t.Fatalf("newAnthropicJudge: %v", err)
	}
	return judge, server
}

// anthropicWire mirrors the decoded request body the SDK sends to
// Beta.Messages.New.
type anthropicWire struct {
	Model       string           `json:"model"`
	MaxTokens   int              `json:"max_tokens"`
	Temperature float64          `json:"temperature"`
	System      []map[string]any `json:"system"`
	Messages    []struct {
		Role    string           `json:"role"`
		Content []map[string]any `json:"content"`
	} `json:"messages"`
	OutputFormat struct {
		Type   string         `json:"type"`
		Schema map[string]any `json:"schema"`
	} `json:"output_format"`
	Thinking map[string]any `json:"thinking"`
}

func decodeAnthropicRequest(t *testing.T, body io.Reader) anthropicWire {
	t.Helper()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	var req anthropicWire
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("decode request body %q: %v", raw, err)
	}
	return req
}

// anthropicEnvelope builds a valid Beta Messages response envelope with one
// text content block.
func anthropicEnvelope(text string, stopReason string) string {
	body := map[string]any{
		"id":    "msg_test",
		"type":  "message",
		"role":  "assistant",
		"model": "test-model",
		"content": []map[string]any{
			{"type": "text", "text": text},
		},
		"stop_reason": stopReason,
		"usage": map[string]any{
			"input_tokens":  10,
			"output_tokens": 5,
		},
	}
	raw, _ := json.Marshal(body)
	return string(raw)
}

// --- baseline request-shape tests (existing body Judge) ---

func TestAnthropicJudgeBaselineRequest(t *testing.T) {
	t.Run("system prompt, truncated user text, settings and maxTokens 1024", func(t *testing.T) {
		long := strings.Repeat("买", 600)
		var captured anthropicWire
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			captured = decodeAnthropicRequest(t, r.Body)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope(`{"verdict":"NORMAL","reason":""}`, "end_turn"))
		}, 50)

		res, err := judge.Judge(context.Background(), long)
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if res.IsAd {
			t.Errorf("IsAd = true, want false")
		}
		if len(captured.System) != 1 {
			t.Fatalf("len(System) = %d, want 1", len(captured.System))
		}
		if captured.System[0]["text"] != systemPrompt {
			t.Errorf("system text = %v, want existing systemPrompt", captured.System[0]["text"])
		}
		if len(captured.Messages) != 1 || captured.Messages[0].Role != "user" {
			t.Fatalf("messages = %+v, want one user message", captured.Messages)
		}
		if len(captured.Messages[0].Content) != 1 {
			t.Fatalf("content blocks = %d, want 1", len(captured.Messages[0].Content))
		}
		userText, _ := captured.Messages[0].Content[0]["text"].(string)
		if got := []rune(userText); len(got) != 50 {
			t.Errorf("user text runes = %d, want 50 (maxChars truncation)", len(got))
		}
		if !strings.HasPrefix(long, userText) {
			t.Errorf("truncated text lost prefix")
		}
		if captured.MaxTokens != 1024 {
			t.Errorf("max_tokens = %d, want 1024", captured.MaxTokens)
		}
		if captured.Temperature != 0 {
			t.Errorf("temperature = %v, want 0", captured.Temperature)
		}
		if v, ok := captured.Thinking["type"].(string); !ok || v != "disabled" {
			t.Errorf("thinking = %v, want disabled", captured.Thinking)
		}
		if captured.OutputFormat.Type != "json_schema" {
			t.Errorf("output_format.type = %q, want json_schema", captured.OutputFormat.Type)
		}
		// The schema helper keeps the properties we rely on.
		props, _ := captured.OutputFormat.Schema["properties"].(map[string]any)
		if _, ok := props["verdict"]; !ok {
			t.Errorf("output_format schema missing verdict property: %v", captured.OutputFormat.Schema)
		}
		if _, ok := props["reason"]; !ok {
			t.Errorf("output_format schema missing reason property: %v", captured.OutputFormat.Schema)
		}
		if captured.Model != "test-model" {
			t.Errorf("model = %q, want test-model", captured.Model)
		}
	})
}

// --- baseline verdict parsing (existing body Judge) ---

func TestAnthropicJudgeBaselineVerdicts(t *testing.T) {
	t.Run("structured AD", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope(`{"verdict":"AD","reason":"vpn promo"}`, "end_turn"))
		}, 100)
		res, err := judge.Judge(context.Background(), "any text")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if !res.IsAd || res.Reason != "vpn promo" {
			t.Errorf("res = %+v, want AD with reason", res)
		}
	})

	t.Run("structured NORMAL", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope(`{"verdict":"NORMAL","reason":""}`, "end_turn"))
		}, 100)
		res, err := judge.Judge(context.Background(), "hello there")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if res.IsAd {
			t.Errorf("IsAd = true, want false")
		}
	})

	t.Run("free-text fallback preserved", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope("AD: selling VPN accounts", "end_turn"))
		}, 100)
		res, err := judge.Judge(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if !res.IsAd || res.Reason != "selling VPN accounts" {
			t.Errorf("res = %+v, want free-text AD fallback", res)
		}
	})

	t.Run("refusal treated as NORMAL", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope("cannot help", "refusal"))
		}, 100)
		res, err := judge.Judge(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if res.IsAd {
			t.Errorf("IsAd = true, want false (fail-open on refusal)")
		}
	})

	t.Run("max_tokens stop treated as NORMAL", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope(`{"verdict":"AD"`, "max_tokens"))
		}, 100)
		res, err := judge.Judge(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if res.IsAd {
			t.Errorf("IsAd = true, want false (fail-open on truncation)")
		}
	})

	t.Run("no text block treated as NORMAL", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope("", "end_turn"))
		}, 100)
		res, err := judge.Judge(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if res.IsAd {
			t.Errorf("IsAd = true, want false (fail-open on empty)")
		}
	})
}

// --- baseline error handling (existing body Judge) ---

func TestAnthropicJudgeBaselineErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("http 500 propagates", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}, 100)
		if _, err := judge.Judge(ctx, "x"); err == nil {
			t.Fatalf("expected error for http 500")
		}
	})

	t.Run("malformed envelope propagates", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "not json at all")
		}, 100)
		if _, err := judge.Judge(ctx, "x"); err == nil {
			t.Fatalf("expected error for malformed response envelope")
		}
	})
}

// Sanity: the SDK's schema helper keeps the properties the ad verdict schema
// relies on (guards against an SDK change silently stripping them).
func TestAnthropicSchemaHelperKeepsProperties(t *testing.T) {
	format := anthropic.BetaJSONSchemaOutputFormat(adVerdictSchema)
	props, ok := format.Schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema properties not a map: %v", format.Schema)
	}
	if _, ok := props["verdict"]; !ok {
		t.Errorf("verdict property stripped")
	}
	if _, ok := props["reason"]; !ok {
		t.Errorf("reason property stripped")
	}
	if _, ok := format.Schema["required"]; !ok {
		t.Errorf("required stripped")
	}
}
