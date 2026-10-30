package adfilter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go-telegram-forwarder-bot/internal/config"

	"go.uber.org/zap"
)

// --- shared profile fixtures ---

// longProfileBio exceeds any body maxChars used below, proving the profile
// user content is not clipped by the body's whole-string truncation.
var longProfileBio = strings.Repeat("开户返佣博彩", 120) // 5 runes x 120 = 600 runes

func profileInputFixture() ProfileInput {
	return ProfileInput{
		Messages:      []string{"你好", "在吗"},
		TotalMessages: 2,
		Sender: ProfileFields{
			DisplayName: "John Smith",
			Username:    "johnsmith",
			Bio:         longProfileBio,
			BioStatus:   ProfileStatusReady,
		},
	}
}

// profileEvidenceQuote is a quote that exists inside longProfileBio.
const profileEvidenceQuote = "开户返佣博彩开户返佣博彩"

const validADVerdictJSON = `{"verdict":"AD","reason":"explicit gambling promotion","evidence":[{"source":"bio","quote":"` + profileEvidenceQuote + `"}]}`
const validNORMALVerdictJSON = `{"verdict":"NORMAL","reason":"","evidence":[]}`

// --- interface conformance (RED: providers do not implement ProfileJudge yet) ---

func TestProvidersImplementProfileJudge(t *testing.T) {
	t.Run("openai", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, openAIChoice(validNORMALVerdictJSON, "stop"))
		}, 100)
		if _, ok := judge.(ProfileJudge); !ok {
			t.Fatalf("openAIJudge does not implement ProfileJudge")
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, anthropicEnvelope(validNORMALVerdictJSON, "end_turn"))
		}, 100)
		if _, ok := judge.(ProfileJudge); !ok {
			t.Fatalf("anthropicJudge does not implement ProfileJudge")
		}
	})
}

// --- OpenAI profile protocol ---

func TestOpenAIJudgeProfileRequest(t *testing.T) {
	t.Run("profile prompt, full JSON user content, maxTokens 1024, schema", func(t *testing.T) {
		in := profileInputFixture()
		var captured openAIWireRequest
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			captured = decodeOpenAIRequest(t, r.Body)
			io.WriteString(w, openAIChoice(validNORMALVerdictJSON, "stop"))
		}, 100) // body maxChars far below the 600-rune bio

		v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
		if err != nil {
			t.Fatalf("JudgeProfile: %v", err)
		}
		if v.Verdict != "NORMAL" {
			t.Errorf("verdict = %q, want NORMAL", v.Verdict)
		}

		if len(captured.Messages) != 2 {
			t.Fatalf("len(Messages) = %d, want 2", len(captured.Messages))
		}
		if captured.Messages[0].Role != "system" || captured.Messages[0].Content != profilePrompt {
			t.Errorf("system message = %q, want profilePrompt", captured.Messages[0].Content)
		}
		userContent := captured.Messages[1].Content
		if captured.Messages[1].Role != "user" {
			t.Errorf("user role = %q", captured.Messages[1].Role)
		}

		// User content must be complete valid JSON representing the input.
		var round ProfileInput
		if err := json.Unmarshal([]byte(userContent), &round); err != nil {
			t.Fatalf("user content is not valid ProfileInput JSON: %v\ncontent: %.200s", err, userContent)
		}
		if round.Sender.Bio != longProfileBio {
			t.Errorf("bio in user content truncated: %d runes, want %d", len([]rune(round.Sender.Bio)), len([]rune(longProfileBio)))
		}
		if round.Sender.DisplayName != "John Smith" || round.Sender.Username != "johnsmith" {
			t.Errorf("sender fields lost: %+v", round.Sender)
		}
		if round.TotalMessages != 2 || len(round.Messages) != 2 {
			t.Errorf("messages fields lost: %+v", round)
		}

		if captured.MaxTokens != 1024 {
			t.Errorf("max_tokens = %d, want 1024", captured.MaxTokens)
		}
		if captured.Temperature != 0 {
			t.Errorf("temperature = %v, want 0", captured.Temperature)
		}
		if captured.ResponseFormat["type"] != "json_object" {
			t.Errorf("response_format = %v, want json_object", captured.ResponseFormat)
		}
		if captured.Thinking == nil || captured.Thinking.Type != "disabled" {
			t.Errorf("thinking = %+v, want disabled", captured.Thinking)
		}
	})
}

func TestOpenAIJudgeProfileVerdicts(t *testing.T) {
	in := profileInputFixture()

	t.Run("valid AD with existing quote", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, openAIChoice(validADVerdictJSON, "stop"))
		}, 100)
		v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
		if err != nil {
			t.Fatalf("JudgeProfile: %v", err)
		}
		if v.Verdict != "AD" || v.Reason != "explicit gambling promotion" {
			t.Errorf("verdict = %+v", v)
		}
		if len(v.Evidence) != 1 || v.Evidence[0].Source != "bio" || v.Evidence[0].Quote != profileEvidenceQuote {
			t.Errorf("evidence = %+v", v.Evidence)
		}
	})

	t.Run("valid NORMAL", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, openAIChoice(validNORMALVerdictJSON, "stop"))
		}, 100)
		v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
		if err != nil {
			t.Fatalf("JudgeProfile: %v", err)
		}
		if v.Verdict != "NORMAL" || v.Reason != "" || len(v.Evidence) != 0 {
			t.Errorf("verdict = %+v", v)
		}
	})
}

func TestOpenAIJudgeProfileFailures(t *testing.T) {
	in := profileInputFixture()

	tests := []struct {
		name         string
		response     string
		wantErr      bool
		wantUnusable bool
	}{
		{
			name:         "truncated output errors",
			response:     openAIChoice(validADVerdictJSON[:20], "length"),
			wantErr:      true,
			wantUnusable: true,
		},
		{
			name:         "empty output errors",
			response:     openAIChoice("", "stop"),
			wantErr:      true,
			wantUnusable: true,
		},
		{
			name:     "invalid JSON free text errors",
			response: openAIChoice("AD: this is spam", "stop"),
			wantErr:  true,
		},
		{
			name:     "valid JSON but missing evidence fields errors",
			response: openAIChoice(`{"verdict":"AD","reason":"x","evidence":[]}`, "stop"),
			wantErr:  true,
		},
		{
			name:     "unknown evidence source errors",
			response: openAIChoice(`{"verdict":"AD","reason":"x","evidence":[{"source":"messages","quote":"你好"}]}`, "stop"),
			wantErr:  true,
		},
		{
			name:     "quote not in input errors",
			response: openAIChoice(`{"verdict":"AD","reason":"x","evidence":[{"source":"bio","quote":"不存在的文字"}]}`, "stop"),
			wantErr:  true,
		},
		{
			name:     "http 500 errors as transport",
			response: "",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, r *http.Request) {
				if tt.name == "http 500 errors as transport" {
					http.Error(w, "boom", http.StatusInternalServerError)
					return
				}
				io.WriteString(w, tt.response)
			}
			judge, _ := newOpenAIJudgeAt(t, handler, 100)
			v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("JudgeProfile succeeded with %+v, want error (no silent success)", v)
			}
			if v.Verdict != "" || v.Reason != "" || len(v.Evidence) != 0 {
				t.Errorf("error case returned partial verdict %+v", v)
			}
			if tt.wantUnusable && !errors.Is(err, errUnusableCompletion) {
				t.Errorf("error %v does not match errUnusableCompletion", err)
			}
			if tt.name == "http 500 errors as transport" && errors.Is(err, errUnusableCompletion) {
				t.Errorf("http 500 misclassified as unusable completion")
			}
		})
	}

	// OpenAI refusal envelopes carry message.refusal with no usable content.
	// The profile path has no fail-open: unusable completions must error.
	t.Run("refusal with null content errors", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,"refusal":"cannot help with that"},"finish_reason":"stop"}]}`)
		}, 100)
		v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
		if err == nil {
			t.Fatalf("JudgeProfile succeeded with %+v, want error", v)
		}
		if !errors.Is(err, errUnusableCompletion) {
			t.Errorf("error %v does not match errUnusableCompletion", err)
		}
		if v.Verdict != "" || v.Reason != "" || len(v.Evidence) != 0 {
			t.Errorf("error case returned partial verdict %+v", v)
		}
	})

	t.Run("refusal with empty content errors", func(t *testing.T) {
		judge, _ := newOpenAIJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"","refusal":"cannot help with that"},"finish_reason":"stop"}]}`)
		}, 100)
		v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
		if err == nil {
			t.Fatalf("JudgeProfile succeeded with %+v, want error", v)
		}
		if !errors.Is(err, errUnusableCompletion) {
			t.Errorf("error %v does not match errUnusableCompletion", err)
		}
		if v.Verdict != "" || v.Reason != "" || len(v.Evidence) != 0 {
			t.Errorf("error case returned partial verdict %+v", v)
		}
	})
}

// --- Anthropic profile protocol ---

func TestAnthropicJudgeProfileRequest(t *testing.T) {
	t.Run("profile prompt, full JSON user content, maxTokens 1024, schema", func(t *testing.T) {
		in := profileInputFixture()
		var captured anthropicWire
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			captured = decodeAnthropicRequest(t, r.Body)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope(validNORMALVerdictJSON, "end_turn"))
		}, 100) // body maxChars far below the 600-rune bio

		v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
		if err != nil {
			t.Fatalf("JudgeProfile: %v", err)
		}
		if v.Verdict != "NORMAL" {
			t.Errorf("verdict = %q, want NORMAL", v.Verdict)
		}

		if len(captured.System) != 1 {
			t.Fatalf("len(System) = %d, want 1", len(captured.System))
		}
		if captured.System[0]["text"] != profilePrompt {
			t.Errorf("system text = %v, want profilePrompt", captured.System[0]["text"])
		}
		if len(captured.Messages) != 1 || captured.Messages[0].Role != "user" {
			t.Fatalf("messages = %+v, want one user message", captured.Messages)
		}
		if len(captured.Messages[0].Content) != 1 {
			t.Fatalf("content blocks = %d, want 1", len(captured.Messages[0].Content))
		}
		userText, _ := captured.Messages[0].Content[0]["text"].(string)

		var round ProfileInput
		if err := json.Unmarshal([]byte(userText), &round); err != nil {
			t.Fatalf("user content is not valid ProfileInput JSON: %v\ncontent: %.200s", err, userText)
		}
		if round.Sender.Bio != longProfileBio {
			t.Errorf("bio in user content truncated: %d runes, want %d", len([]rune(round.Sender.Bio)), len([]rune(longProfileBio)))
		}
		if round.Sender.DisplayName != "John Smith" || round.Sender.Username != "johnsmith" {
			t.Errorf("sender fields lost: %+v", round.Sender)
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
		props, _ := captured.OutputFormat.Schema["properties"].(map[string]any)
		for _, want := range []string{"verdict", "reason", "evidence"} {
			if _, ok := props[want]; !ok {
				t.Errorf("output_format schema missing %q property: %v", want, captured.OutputFormat.Schema)
			}
		}
	})
}

func TestAnthropicJudgeProfileVerdicts(t *testing.T) {
	in := profileInputFixture()

	t.Run("valid AD with existing quote", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope(validADVerdictJSON, "end_turn"))
		}, 100)
		v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
		if err != nil {
			t.Fatalf("JudgeProfile: %v", err)
		}
		if v.Verdict != "AD" || v.Reason != "explicit gambling promotion" {
			t.Errorf("verdict = %+v", v)
		}
		if len(v.Evidence) != 1 || v.Evidence[0].Source != "bio" || v.Evidence[0].Quote != profileEvidenceQuote {
			t.Errorf("evidence = %+v", v.Evidence)
		}
	})

	t.Run("valid NORMAL", func(t *testing.T) {
		judge, _ := newAnthropicJudgeAt(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, anthropicEnvelope(validNORMALVerdictJSON, "end_turn"))
		}, 100)
		v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
		if err != nil {
			t.Fatalf("JudgeProfile: %v", err)
		}
		if v.Verdict != "NORMAL" || v.Reason != "" || len(v.Evidence) != 0 {
			t.Errorf("verdict = %+v", v)
		}
	})
}

func TestAnthropicJudgeProfileFailures(t *testing.T) {
	in := profileInputFixture()

	tests := []struct {
		name         string
		response     string
		stopReason   string
		httpStatus   int
		wantUnusable bool
	}{
		{
			name:         "truncated output errors",
			response:     validADVerdictJSON[:20],
			stopReason:   "max_tokens",
			wantUnusable: true,
		},
		{
			name:         "empty output errors",
			response:     "",
			stopReason:   "end_turn",
			wantUnusable: true,
		},
		{
			name:         "refused output errors",
			response:     "cannot help",
			stopReason:   "refusal",
			wantUnusable: true,
		},
		{
			name:       "invalid JSON free text errors",
			response:   "AD: this is spam",
			stopReason: "end_turn",
		},
		{
			name:       "valid JSON but missing evidence fields errors",
			response:   `{"verdict":"AD","reason":"x","evidence":[]}`,
			stopReason: "end_turn",
		},
		{
			name:       "unknown evidence source errors",
			response:   `{"verdict":"AD","reason":"x","evidence":[{"source":"messages","quote":"你好"}]}`,
			stopReason: "end_turn",
		},
		{
			name:       "quote not in input errors",
			response:   `{"verdict":"AD","reason":"x","evidence":[{"source":"bio","quote":"不存在的文字"}]}`,
			stopReason: "end_turn",
		},
		{
			name:       "http 500 errors as transport",
			httpStatus: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, r *http.Request) {
				if tt.httpStatus != 0 {
					http.Error(w, "boom", tt.httpStatus)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, anthropicEnvelope(tt.response, tt.stopReason))
			}
			judge, _ := newAnthropicJudgeAt(t, handler, 100)
			v, err := asProfileJudge(t, judge).JudgeProfile(context.Background(), in)
			if err == nil {
				t.Fatalf("JudgeProfile succeeded with %+v, want error (no silent success)", v)
			}
			if v.Verdict != "" || v.Reason != "" || len(v.Evidence) != 0 {
				t.Errorf("error case returned partial verdict %+v", v)
			}
			if tt.wantUnusable && !errors.Is(err, errUnusableCompletion) {
				t.Errorf("error %v does not match errUnusableCompletion", err)
			}
			if tt.httpStatus != 0 && errors.Is(err, errUnusableCompletion) {
				t.Errorf("http %d misclassified as unusable completion", tt.httpStatus)
			}
		})
	}
}

// --- helpers ---

func asProfileJudge(t *testing.T, j Judge) ProfileJudge {
	t.Helper()
	pj, ok := j.(ProfileJudge)
	if !ok {
		t.Fatalf("judge %T does not implement ProfileJudge", j)
	}
	return pj
}

// --- prompt content guardrails ---

func TestProfilePromptContent(t *testing.T) {
	t.Run("declares untrusted JSON input and instruction injection defense", func(t *testing.T) {
		lower := strings.ToLower(profilePrompt)
		for _, want := range []string{"untrusted", "json", "instruction", "never follow"} {
			if !strings.Contains(lower, want) {
				t.Errorf("profilePrompt missing %q", want)
			}
		}
	})

	t.Run("includes valid AD and NORMAL JSON examples", func(t *testing.T) {
		if !strings.Contains(profilePrompt, `{"verdict":"AD","reason":"explicit gambling promotion","evidence":[{"source":"display_name","quote":"开户返佣"}]}`) {
			t.Errorf("profilePrompt missing AD example")
		}
		if !strings.Contains(profilePrompt, `{"verdict":"NORMAL","reason":"","evidence":[]}`) {
			t.Errorf("profilePrompt missing NORMAL example")
		}
	})

	t.Run("mentions evidence sources and doubt policy", func(t *testing.T) {
		lower := strings.ToLower(profilePrompt)
		for _, want := range []string{"display_name", "username", "bio", "normal"} {
			if !strings.Contains(lower, want) {
				t.Errorf("profilePrompt missing %q", want)
			}
		}
	})
}

// --- profile verdict schema shape ---

func TestProfileVerdictSchemaShape(t *testing.T) {
	schema := profileVerdictSchema
	if schema["type"] != "object" {
		t.Errorf("type = %v, want object", schema["type"])
	}
	props := schema["properties"].(map[string]any)
	if len(props) != 3 {
		t.Fatalf("properties = %v, want exactly verdict/reason/evidence", props)
	}
	verdict := props["verdict"].(map[string]any)
	if verdict["type"] != "string" {
		t.Errorf("verdict type = %v", verdict["type"])
	}
	enumVals, ok := verdict["enum"].([]string)
	if !ok || len(enumVals) != 2 || enumVals[0] != "AD" || enumVals[1] != "NORMAL" {
		t.Errorf("verdict enum = %v", verdict["enum"])
	}
	reason := props["reason"].(map[string]any)
	if reason["type"] != "string" {
		t.Errorf("reason type = %v", reason["type"])
	}
	evidence := props["evidence"].(map[string]any)
	if evidence["type"] != "array" {
		t.Errorf("evidence type = %v", evidence["type"])
	}
	evItem := evidence["items"].(map[string]any)
	evProps := evItem["properties"].(map[string]any)
	if len(evProps) != 2 {
		t.Errorf("evidence item properties = %v, want source+quote", evProps)
	}
	srcEnum, ok := evProps["source"].(map[string]any)["enum"].([]string)
	if !ok || len(srcEnum) != 3 || srcEnum[0] != "display_name" || srcEnum[1] != "username" || srcEnum[2] != "bio" {
		t.Errorf("source enum = %v", evProps["source"])
	}
	if _, ok := evProps["quote"]; !ok {
		t.Errorf("evidence item missing quote property")
	}
	if schema["additionalProperties"] != false {
		t.Errorf("top additionalProperties = %v, want false", schema["additionalProperties"])
	}
	if evItem["additionalProperties"] != false {
		t.Errorf("evidence item additionalProperties = %v, want false", evItem["additionalProperties"])
	}
	req := schema["required"].([]string)
	if len(req) != 3 || req[0] != "verdict" || req[1] != "reason" || req[2] != "evidence" {
		t.Errorf("required = %v", req)
	}
	evReq := evItem["required"].([]string)
	if len(evReq) != 2 || evReq[0] != "source" || evReq[1] != "quote" {
		t.Errorf("evidence required = %v", evReq)
	}
}

// Guard: config provider path still constructs concrete judges implementing
// ProfileJudge (no signature drift in the factory). Construction only: the
// handler fails the test if any request actually arrives.
func TestNewJudgeConstructsConcrete(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic", "claude"} {
		t.Run(provider, func(t *testing.T) {
			var gotRequest atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotRequest.Store(true)
				http.Error(w, "unexpected request", http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)

			cfg := &config.LLMAdFilterConfig{Provider: provider, APIKey: "fake-key", BaseURL: server.URL, Model: "fake-model"}
			judge, err := NewJudge(cfg, &config.ProxyConfig{}, zap.NewNop())
			if err != nil {
				t.Fatalf("NewJudge(provider=%q): %v", provider, err)
			}
			if _, ok := judge.(ProfileJudge); !ok {
				t.Errorf("NewJudge-constructed %s judge (%T) does not implement ProfileJudge", provider, judge)
			}
			if gotRequest.Load() {
				t.Errorf("NewJudge(provider=%q) contacted the endpoint during construction", provider)
			}
		})
	}
}
