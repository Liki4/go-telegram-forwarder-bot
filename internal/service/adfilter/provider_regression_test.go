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

	"go.uber.org/zap"
)

// --- shared harness ---

func newOpenAIJudgeAt(t *testing.T, handler http.HandlerFunc, maxChars int) (Judge, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	httpClient := &http.Client{Timeout: 5 * time.Second}
	cfg := &config.LLMAdFilterConfig{
		Provider:       "openai",
		APIKey:         "test-key",
		BaseURL:        server.URL,
		Model:          "test-model",
		MaxTextChars:   maxChars,
		TimeoutSeconds: 5,
	}
	return newOpenAIJudge(cfg, httpClient, zap.NewNop()), server
}

type openAIWireRequest struct {
	Model          string            `json:"model"`
	MaxTokens      int               `json:"max_tokens"`
	Temperature    float64           `json:"temperature"`
	Seed           *int              `json:"seed"`
	Thinking       *thinkingParam    `json:"thinking"`
	ResponseFormat map[string]string `json:"response_format"`
	Messages       []openAIMessage   `json:"messages"`
}

func decodeOpenAIRequest(t *testing.T, body io.Reader) openAIWireRequest {
	t.Helper()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	var req openAIWireRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("decode request body %q: %v", raw, err)
	}
	return req
}

func openAIChoice(content string, finish string) string {
	body := map[string]any{
		"choices": []map[string]any{
			{
				"message":       map[string]string{"role": "assistant", "content": content},
				"finish_reason": finish,
			},
		},
	}
	raw, _ := json.Marshal(body)
	return string(raw)
}

// --- baseline request-shape tests (existing body Judge) ---

func TestOpenAIJudgeBaselineRequest(t *testing.T) {
	t.Run("system prompt, truncated user text, settings and maxTokens 256", func(t *testing.T) {
		long := strings.Repeat("买", 600)
		var captured openAIWireRequest
		var auth string
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			auth = r.Header.Get("Authorization")
			captured = decodeOpenAIRequest(t, r.Body)
			io.WriteString(w, openAIChoice(`{"verdict":"NORMAL","reason":""}`, "stop"))
		}, 50)

		res, err := judge.Judge(context.Background(), long)
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if res.IsAd {
			t.Errorf("IsAd = true, want false")
		}
		if auth != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", auth)
		}
		if len(captured.Messages) != 2 {
			t.Fatalf("len(Messages) = %d, want 2", len(captured.Messages))
		}
		if captured.Messages[0].Role != "system" || captured.Messages[0].Content != systemPrompt {
			t.Errorf("system message = %q, want existing systemPrompt", captured.Messages[0].Content)
		}
		if captured.Messages[1].Role != "user" {
			t.Errorf("user role = %q", captured.Messages[1].Role)
		}
		if got := []rune(captured.Messages[1].Content); len(got) != 50 {
			t.Errorf("user content runes = %d, want 50 (maxChars truncation)", len(got))
		}
		if !strings.HasPrefix(long, captured.Messages[1].Content) {
			t.Errorf("truncated text lost prefix")
		}
		if captured.MaxTokens != 256 {
			t.Errorf("max_tokens = %d, want 256", captured.MaxTokens)
		}
		if captured.Temperature != 0 {
			t.Errorf("temperature = %v, want 0", captured.Temperature)
		}
		if captured.Seed == nil || *captured.Seed != 0 {
			t.Errorf("seed = %v, want 0", captured.Seed)
		}
		if captured.Thinking == nil || captured.Thinking.Type != "disabled" {
			t.Errorf("thinking = %+v, want disabled", captured.Thinking)
		}
		if captured.ResponseFormat["type"] != "json_object" {
			t.Errorf("response_format = %v, want json_object", captured.ResponseFormat)
		}
		if captured.Model != "test-model" {
			t.Errorf("model = %q, want test-model", captured.Model)
		}
	})
}

// --- baseline verdict parsing (existing body Judge) ---

func TestOpenAIJudgeBaselineVerdicts(t *testing.T) {
	t.Run("structured AD", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, openAIChoice(`{"verdict":"AD","reason":"vpn promo"}`, "stop"))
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
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, openAIChoice(`{"verdict":"NORMAL","reason":""}`, "stop"))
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
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, openAIChoice("AD: selling VPN accounts", "stop"))
		}, 100)
		res, err := judge.Judge(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if !res.IsAd || res.Reason != "selling VPN accounts" {
			t.Errorf("res = %+v, want free-text AD fallback", res)
		}
	})

	t.Run("truncated response treated as NORMAL", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, openAIChoice(`{"verdict":"AD"`, "length"))
		}, 100)
		res, err := judge.Judge(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if res.IsAd {
			t.Errorf("IsAd = true, want false (fail-open on length)")
		}
	})

	t.Run("empty content treated as NORMAL", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, openAIChoice("", "stop"))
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

func TestOpenAIJudgeBaselineErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("http 500 propagates", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}, 100)
		if _, err := judge.Judge(ctx, "x"); err == nil {
			t.Fatalf("expected error for http 500")
		}
	})

	t.Run("malformed envelope propagates", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "not json at all")
		}, 100)
		if _, err := judge.Judge(ctx, "x"); err == nil {
			t.Fatalf("expected error for malformed response envelope")
		}
	})

	t.Run("api error envelope propagates", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"error":{"message":"bad key","type":"auth"}}`)
		}, 100)
		if _, err := judge.Judge(ctx, "x"); err == nil {
			t.Fatalf("expected error for api error envelope")
		}
	})

	t.Run("no choices propagates", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"choices":[]}`)
		}, 100)
		if _, err := judge.Judge(ctx, "x"); err == nil {
			t.Fatalf("expected error for empty choices")
		}
	})

	// A refusal envelope carries message.refusal (a free-text string) with no
	// usable content. The body path fails open: NORMAL, nil error.
	t.Run("refusal with null content treated as NORMAL", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,"refusal":"cannot help with that"},"finish_reason":"stop"}]}`)
		}, 100)
		res, err := judge.Judge(ctx, "hello")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if res.IsAd {
			t.Errorf("IsAd = true, want false (fail-open on refusal)")
		}
	})

	t.Run("refusal with empty content treated as NORMAL", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"","refusal":"cannot help with that"},"finish_reason":"stop"}]}`)
		}, 100)
		res, err := judge.Judge(ctx, "hello")
		if err != nil {
			t.Fatalf("Judge: %v", err)
		}
		if res.IsAd {
			t.Errorf("IsAd = true, want false (fail-open on refusal)")
		}
	})
}
