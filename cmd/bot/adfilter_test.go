package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/service/adfilter"
)

// --- construction wiring ---

func TestBuildLLMBatcherUnconfiguredReturnsNil(t *testing.T) {
	cfg := &config.Config{}

	batcher, err := buildLLMBatcher(cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("buildLLMBatcher(unconfigured) error = %v, want nil", err)
	}
	if batcher != nil {
		t.Errorf("buildLLMBatcher(unconfigured) = %v, want nil batcher", batcher)
	}
}

func TestBuildLLMBatcherConstructionMakesNoRequests(t *testing.T) {
	for _, mode := range []string{"off", "observe", "block"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Error(w, "unexpected request", http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)

			cfg := wiringTestConfig(server.URL)
			cfg.LLMAdFilter.ProfileBait.Mode = mode
			batcher, err := buildLLMBatcher(cfg, zap.NewNop())
			if err != nil {
				t.Fatalf("buildLLMBatcher(mode=%s) error = %v", mode, err)
			}
			if batcher == nil {
				t.Fatalf("buildLLMBatcher(mode=%s) = nil, want a batcher", mode)
			}
			t.Cleanup(batcher.FlushAll)
			if requests.Load() != 0 {
				t.Errorf("construction made %d endpoint requests, want 0", requests.Load())
			}
		})
	}
}

func TestBuildLLMBatcherPropagatesJudgeErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mutate  func(*config.Config)
		wantSub string
	}{
		{name: "missing api key", mutate: func(c *config.Config) { c.LLMAdFilter.APIKey = "" }, wantSub: "api_key"},
		{name: "missing model", mutate: func(c *config.Config) { c.LLMAdFilter.Model = "" }, wantSub: "model"},
		{name: "unknown provider", mutate: func(c *config.Config) { c.LLMAdFilter.Provider = "not-a-provider" }, wantSub: "provider"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.LLMAdFilter = config.LLMAdFilterConfig{
				Provider:           "openai",
				APIKey:             "sk-test-wiring",
				Model:              "wiring-test-model",
				BaseURL:            "http://127.0.0.1:0",
				BatchWindowSeconds: 1,
				ProfileBait:        config.ProfileBaitConfig{Mode: "observe", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3},
			}
			tt.mutate(cfg)

			batcher, err := buildLLMBatcher(cfg, zap.NewNop())
			if err == nil {
				t.Fatalf("buildLLMBatcher(%s) succeeded with %v, want error", tt.name, batcher)
			}
			if batcher != nil {
				t.Errorf("buildLLMBatcher(%s) returned a batcher alongside the error", tt.name)
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error %q does not mention %q", err.Error(), tt.wantSub)
			}
		})
	}
}

// --- end-to-end batcher behavior through the real wiring ---

func TestBuildLLMBatcherEndToEnd(t *testing.T) {
	const (
		greeting    = "你好"
		displayName = "开户返佣"
		profileBio  = "开户返佣博彩"
		apiKey      = "sk-wiring-secret"
		adVerdict   = `{"verdict":"AD","reason":"explicit gambling promotion","evidence":[{"source":"display_name","quote":"` + displayName + `"}]}`
	)
	for _, mode := range []string{"off", "observe", "block"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var bodyUserContents []string
			var profileInputs []adfilter.ProfileInput
			var profileRaw []string
			var secretLeaked bool

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request body: %v", err)
					return
				}
				if strings.Contains(string(raw), apiKey) {
					mu.Lock()
					secretLeaked = true
					mu.Unlock()
				}
				var req struct {
					Messages []struct {
						Role    string `json:"role"`
						Content string `json:"content"`
					} `json:"messages"`
				}
				if err := json.Unmarshal(raw, &req); err != nil || len(req.Messages) != 2 {
					t.Errorf("unexpected request shape: %v (%.200s)", err, raw)
					return
				}
				user := req.Messages[1].Content

				var probe map[string]json.RawMessage
				if err := json.Unmarshal([]byte(user), &probe); err == nil && probe["sender_profile"] != nil {
					var in adfilter.ProfileInput
					if err := json.Unmarshal([]byte(user), &in); err != nil {
						t.Errorf("profile user content is not valid ProfileInput JSON: %v", err)
						return
					}
					mu.Lock()
					profileInputs = append(profileInputs, in)
					profileRaw = append(profileRaw, string(raw))
					mu.Unlock()
					io.WriteString(w, wiringOpenAIChoice(adVerdict, "stop"))
					return
				}

				mu.Lock()
				bodyUserContents = append(bodyUserContents, user)
				mu.Unlock()
				io.WriteString(w, wiringOpenAIChoice(`{"verdict":"NORMAL","reason":""}`, "stop"))
			}))
			t.Cleanup(server.Close)

			cfg := wiringTestConfig(server.URL)
			cfg.LLMAdFilter.APIKey = apiKey
			cfg.LLMAdFilter.ProfileBait.Mode = mode
			batcher, err := buildLLMBatcher(cfg, zap.NewNop())
			if err != nil {
				t.Fatalf("buildLLMBatcher(mode=%s): %v", mode, err)
			}
			t.Cleanup(batcher.FlushAll)

			approved := make(chan struct{}, 4)
			rejected := make(chan adfilter.RejectMeta, 4)
			detected := make(chan adfilter.ProfileEvent, 4)
			var loads atomic.Int32
			item := &adfilter.BatchedItem{
				Text:      greeting,
				MessageID: 1,
				Sender:    adfilter.SenderSnapshot{DisplayName: displayName, Eligible: true},
				ProfileLoader: func(context.Context) (string, error) {
					loads.Add(1)
					return profileBio, nil
				},
				OnApprove:         func() { approved <- struct{}{} },
				OnReject:          func(meta adfilter.RejectMeta) { rejected <- meta },
				OnProfileDetected: func(event adfilter.ProfileEvent) { detected <- event },
			}
			batcher.Submit(adfilter.BatchKey{BotID: uuid.New(), UserID: 42}, item)

			// Fixed 1s batch window: wait on channels with a bounded deadline
			// instead of sleeping an arbitrary duration.
			deadline := time.After(15 * time.Second)
			var gotApproved int
			var gotRejected []adfilter.RejectMeta
			var gotEvents []adfilter.ProfileEvent
		wait:
			for {
				select {
				case <-approved:
					gotApproved++
				case meta := <-rejected:
					gotRejected = append(gotRejected, meta)
				case event := <-detected:
					gotEvents = append(gotEvents, event)
				case <-deadline:
					t.Fatal("batcher did not dispatch before the deadline")
				default:
					if gotApproved+len(gotRejected) == 1 {
						break wait
					}
					// Drain any event delivered right after the terminal callback.
					time.Sleep(10 * time.Millisecond)
				}
			}
			for {
				select {
				case event := <-detected:
					gotEvents = append(gotEvents, event)
					continue
				case meta := <-rejected:
					gotRejected = append(gotRejected, meta)
					continue
				default:
				}
				break
			}

			mu.Lock()
			defer mu.Unlock()
			switch mode {
			case "off":
				if gotApproved != 1 || len(gotRejected) != 0 || len(gotEvents) != 0 {
					t.Errorf("off mode: approve/reject/event = %d/%d/%d, want 1/0/0", gotApproved, len(gotRejected), len(gotEvents))
				}
				if len(bodyUserContents) != 1 || bodyUserContents[0] != greeting {
					t.Errorf("off mode body requests = %v, want exactly one with %q", bodyUserContents, greeting)
				}
				if len(profileInputs) != 0 || loads.Load() != 0 {
					t.Errorf("off mode performed profile work: requests=%d loads=%d", len(profileInputs), loads.Load())
				}
			case "observe":
				if gotApproved != 1 || len(gotRejected) != 0 || len(gotEvents) != 1 {
					t.Errorf("observe mode: approve/reject/event = %d/%d/%d, want 1/0/1", gotApproved, len(gotRejected), len(gotEvents))
				}
			case "block":
				if gotApproved != 0 || len(gotRejected) != 1 || len(gotEvents) != 1 {
					t.Errorf("block mode: approve/reject/event = %d/%d/%d, want 0/1/1", gotApproved, len(gotRejected), len(gotEvents))
				}
				if len(gotRejected) == 1 && gotRejected[0].Kind != "profile_bait" {
					t.Errorf("block mode rejection = %+v, want Kind profile_bait", gotRejected[0])
				}
			}
			if mode != "off" {
				if len(bodyUserContents) != 1 || bodyUserContents[0] != greeting {
					t.Errorf("%s mode body requests = %v, want exactly one with %q", mode, bodyUserContents, greeting)
				}
				if len(profileInputs) != 1 || loads.Load() != 1 {
					t.Errorf("%s mode profile requests/loads = %d/%d, want 1/1", mode, len(profileInputs), loads.Load())
				}
				if len(profileInputs) == 1 {
					in := profileInputs[0]
					if in.Sender.DisplayName != displayName || in.Sender.Bio != profileBio || in.Sender.BioStatus != adfilter.ProfileStatusReady {
						t.Errorf("profile input sender = %+v, want name %q, ready bio %q", in.Sender, displayName, profileBio)
					}
					if len(in.Messages) != 1 || in.Messages[0] != greeting {
						t.Errorf("profile input messages = %v, want [%q]", in.Messages, greeting)
					}
				}
				if len(gotEvents) == 1 {
					event := gotEvents[0]
					if event.Mode != mode || event.MessageCount != 1 {
						t.Errorf("profile event mode/count = %q/%d, want %q/1", event.Mode, event.MessageCount, mode)
					}
					if len(event.Evidence) != 1 || event.Evidence[0].Quote != displayName {
						t.Errorf("profile event evidence = %+v, want quote %q", event.Evidence, displayName)
					}
				}
			}
			if secretLeaked {
				t.Error("API key appeared in a request body")
			}
			if len(bodyUserContents) == 1 && strings.Contains(bodyUserContents[0], profileBio) {
				t.Error("profile bio leaked into the body prompt")
			}
		})
	}
}

// --- config example / defaults integration (synthetic YAML only) ---

func TestLoadFromFileProfileBaitIntegration(t *testing.T) {
	baseLLM := `
llm_ad_filter:
  provider: "openai"
  api_key: "sk-fake-wiring"
  model: "fake-wiring-model"
`
	tests := []struct {
		name     string
		llmBlock string
		wantErr  bool
		wantMode string
		wantTTL  int
		wantWait int
	}{
		{
			name:     "defaults when profile_bait omitted",
			llmBlock: baseLLM,
			wantMode: "off", wantTTL: 300, wantWait: 3,
		},
		{
			name: "nested observe values parse",
			llmBlock: baseLLM + `  profile_bait:
    mode: "observe"
    cache_ttl_seconds: 600
    lookup_timeout_seconds: 9
`,
			wantMode: "observe", wantTTL: 600, wantWait: 9,
		},
		{
			name: "nested block values parse",
			llmBlock: baseLLM + `  profile_bait:
    mode: "block"
    cache_ttl_seconds: 120
    lookup_timeout_seconds: 2
`,
			wantMode: "block", wantTTL: 120, wantWait: 2,
		},
		{
			name: "invalid mode fails",
			llmBlock: baseLLM + `  profile_bait:
    mode: "sometimes"
`,
			wantErr: true,
		},
		{
			name: "nonpositive cache ttl fails",
			llmBlock: baseLLM + `  profile_bait:
    mode: "off"
    cache_ttl_seconds: 0
`,
			wantErr: true,
		},
		{
			name: "nonpositive lookup timeout fails",
			llmBlock: baseLLM + `  profile_bait:
    mode: "off"
    lookup_timeout_seconds: -1
`,
			wantErr: true,
		},
		{
			name: "observe without llm credentials fails",
			llmBlock: `llm_ad_filter:
  profile_bait:
    mode: "observe"
`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetWiringViper(t)
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			yaml := `
manager_bot:
  token: "fake-manager-token"
  superusers: [123456]
database:
  type: "sqlite"
  dsn: "test.db"
log:
  level: "debug"
  output: "stdout"
  file_path: "bot.log"
` + tt.llmBlock
			if err := os.WriteFile(cfgPath, []byte(yaml), 0644); err != nil {
				t.Fatalf("write config: %v", err)
			}

			cfg, err := config.LoadFromFile(cfgPath)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("LoadFromFile(%s) succeeded, want error", tt.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadFromFile(%s): %v", tt.name, err)
			}
			pb := cfg.LLMAdFilter.ProfileBait
			if pb.Mode != tt.wantMode || pb.CacheTTLSeconds != tt.wantTTL || pb.LookupTimeoutSeconds != tt.wantWait {
				t.Errorf("profile_bait = %+v, want mode=%q ttl=%d wait=%d", pb, tt.wantMode, tt.wantTTL, tt.wantWait)
			}
		})
	}
}

// --- helpers ---

func wiringTestConfig(baseURL string) *config.Config {
	cfg := &config.Config{}
	cfg.LLMAdFilter = config.LLMAdFilterConfig{
		Provider:           "openai",
		APIKey:             "sk-test-wiring",
		BaseURL:            baseURL,
		Model:              "wiring-test-model",
		TimeoutSeconds:     5,
		MaxTextChars:       500,
		BatchWindowSeconds: 1,
		ProfileBait:        config.ProfileBaitConfig{Mode: "off", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3},
	}
	return cfg
}

func wiringOpenAIChoice(content, finish string) string {
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%s},"finish_reason":%s}]}`,
		mustJSONString(content), mustJSONString(finish))
}

func mustJSONString(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// resetWiringViper resets global viper state before/after each test. Tests
// using it must NOT use t.Parallel because viper uses package-level globals.
func resetWiringViper(t *testing.T) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
}
