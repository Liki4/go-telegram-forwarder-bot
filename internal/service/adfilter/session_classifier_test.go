package adfilter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-telegram-forwarder-bot/internal/config"

	"go.uber.org/zap"
)

const reviewSession = `{"items":[{"kind":"contact"},{"text":"你好"}],"history":[{"kind":"sticker"}]}`

func TestSessionClassificationWire(t *testing.T) {
	for _, tc := range []struct{ provider, model string }{
		{"openai", "generic"}, {"openai", "deepseek-v4-flash"}, {"anthropic", "test-claude"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			const response = `{"verdict":"AD","reason":"profile_bait"}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.provider == "anthropic" {
					var req anthropicWire
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 1 || len(req.Messages[0].Content) != 1 || req.Messages[0].Content[0]["text"] != reviewSession || req.OutputFormat.Type != "json_schema" || r.Header.Get("X-Api-Key") != "fake" {
						t.Errorf("invalid Anthropic session request: %+v (%v)", req, err)
					}
					io.WriteString(w, anthropicEnvelope(response, "end_turn"))
					return
				}
				var req openAIWireRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || req.Messages[1].Content != reviewSession || req.ResponseFormat["type"] != "json_object" || r.Header.Get("Authorization") != "Bearer fake" || r.URL.Path != "/chat/completions" {
					t.Errorf("invalid OpenAI session request: %+v (%v)", req, err)
				}
				if req.Seed != nil || (tc.model == "generic" && req.Thinking != nil) || (tc.model != "generic" && (req.Thinking == nil || req.Thinking.Type != "disabled")) {
					t.Errorf("wrong client-specific options for %s: %+v", tc.model, req)
				}
				io.WriteString(w, openAIChoice(response, "stop"))
			}))
			defer server.Close()
			c, err := NewSessionClassifier(&config.LLMAdFilterConfig{Provider: tc.provider, Model: tc.model, APIKey: "fake", BaseURL: server.URL, MaxTextChars: 2}, &config.ProxyConfig{}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.Classify(context.Background(), []byte(reviewSession))
			if err != nil || result != (SessionVerdict{Verdict: "AD", Reason: "profile_bait"}) {
				t.Fatalf("verdict=%+v err=%v", result, err)
			}
		})
	}
}

func TestSessionRejectsInvalidAndUnusableOutput(t *testing.T) {
	for _, tc := range []struct{ name, envelope, want string }{
		{"normal", openAIChoice(`{"reason":"","verdict":"NORMAL"}`, "stop"), "NORMAL"},
		{"uncertain", openAIChoice(`{"verdict":"UNCERTAIN","reason":"insufficient_evidence"}`, "stop"), "UNCERTAIN"},
		{"empty", openAIChoice("", "stop"), ""},
		{"truncated", openAIChoice(`{"verdict":"NORMAL","reason":""}`, "length"), ""},
		{"refusal", openAIChoice(`{"verdict":"NORMAL","reason":""}`, "content_filter"), ""},
		{"free_text", openAIChoice("NORMAL", "stop"), ""},
		{"missing", openAIChoice(`{}`, "stop"), ""},
		{"null", openAIChoice(`{"verdict":"NORMAL","reason":null}`, "stop"), ""},
		{"duplicate", openAIChoice(`{"verdict":"AD","verdict":"NORMAL","reason":""}`, "stop"), ""},
		{"unsafe_reason", openAIChoice(`{"verdict":"AD","reason":"private sample"}`, "stop"), ""},
		{"extra", openAIChoice(`{"verdict":"AD","reason":"promotion","raw":"private sample"}`, "stop"), ""},
		{"trailing", openAIChoice(`{"verdict":"NORMAL","reason":""}{}`, "stop"), ""},
		{"unknown", openAIChoice(`{"verdict":"SPAM","reason":""}`, "stop"), ""},
		{"provider_error", `{"error":{"message":"private sample"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, tc.envelope) }))
			defer server.Close()
			c, err := NewSessionClassifier(&config.LLMAdFilterConfig{Provider: "openai", Model: "test", APIKey: "fake", BaseURL: server.URL}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.Classify(context.Background(), []byte(reviewSession))
			if result.Verdict != tc.want || (err == nil) != (tc.want != "") || err != nil && strings.Contains(err.Error(), "private sample") {
				t.Fatalf("verdict=%+v err=%v", result, err)
			}
		})
	}
}

func TestSystemOneNoul(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{`0.999`, "AD"}, {`0.001`, "NORMAL"}, {`0.55`, "UNCERTAIN"}, {`null`, ""}, {`-1`, ""}, {`1.2`, ""}, {`true`, ""}, {`"0.9"`, ""},
	} {
		t.Run(tc.value, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Model, State string
					Questions    map[string]struct{ Type, Instructions string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State != reviewSession || req.Model != "decision-test" || req.Questions["spam"].Type != "noul" || req.Questions["spam"].Instructions == "" || r.URL.Path != "/v1/systemone" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer fake" {
					t.Errorf("bad decision request: %+v (%v)", req, err)
				}
				io.WriteString(w, `{"answers":{"spam":{"type":"noul","noul":`+tc.value+`}},"usage":{"input_tokens":111,"output_tokens":0}}`)
			}))
			defer server.Close()
			c, err := NewDecisionClassifier(server.URL+"/v1/", "fake", "decision-test", &config.ProxyConfig{})
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.Classify(context.Background(), []byte(reviewSession))
			if result.Verdict != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("verdict=%+v err=%v", result, err)
			}
		})
	}
}

func TestSessionRejectsContradictoryAnthropicBlocks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"{\"verdict\":\"NORMAL\",\"reason\":\"\"}"},{"type":"text","text":"AD"}],"stop_reason":"end_turn"}`)
	}))
	defer server.Close()
	lm, err := NewSessionClassifier(&config.LLMAdFilterConfig{Provider: "anthropic", Model: "test", APIKey: "fake", BaseURL: server.URL}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := lm.Classify(context.Background(), []byte(reviewSession)); !errors.Is(err, errUnusableCompletion) || v != (SessionVerdict{}) {
		t.Errorf("conflicting blocks accepted: %+v (%v)", v, err)
	}
}

func TestSessionRefusesToRedirectPrivateData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/outside" {
			t.Error("redirected private payload")
			return
		}
		http.Redirect(w, r, "/outside", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	for _, provider := range []string{"openai", "anthropic"} {
		lm, err := NewSessionClassifier(&config.LLMAdFilterConfig{Provider: provider, Model: "test", APIKey: "fake", BaseURL: server.URL}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := lm.Classify(context.Background(), []byte(reviewSession)); err == nil {
			t.Error("redirect accepted")
		}
	}
}

func TestSessionClassifiersProtectPayload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer " {
			t.Error("unexpected empty authorization")
		}
		http.Error(w, "sensitive provider response", http.StatusForbidden)
	}))
	defer server.Close()
	dm, err := NewDecisionClassifier(server.URL, "", "tester", nil)
	if err != nil {
		t.Fatal(err)
	}
	lm, err := NewSessionClassifier(&config.LLMAdFilterConfig{Provider: "openai", Model: "test", APIKey: "fake", BaseURL: server.URL}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []SessionClassifier{lm, dm} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.Classify(ctx, []byte(reviewSession)); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled: %v", err)
		}
		if v, err := c.Classify(context.Background(), []byte(reviewSession)); err == nil || strings.Contains(err.Error(), "sensitive") || v != (SessionVerdict{}) {
			t.Errorf("response exposed: %+v %v", v, err)
		}
	}
	if c, err := NewSessionClassifier(nil, nil, nil); c != nil || err != nil {
		t.Errorf("unconfigured LLM should be disabled")
	}
	if c, err := NewDecisionClassifier("", "", "", nil); c != nil || err != nil {
		t.Errorf("unconfigured DM should be disabled")
	}
	if c, err := NewDecisionClassifier(server.URL, "", "", nil); c != nil || err == nil {
		t.Errorf("partial config accepted")
	}
}
