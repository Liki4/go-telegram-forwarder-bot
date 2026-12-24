package adfilter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"go-telegram-forwarder-bot/internal/config"

	"go.uber.org/zap"
)

type openAIJudge struct {
	httpClient *http.Client
	endpoint   string
	apiKey     string
	model      string
	maxChars   int
	timeout    time.Duration
	logger     *zap.Logger
}

func newOpenAIJudge(cfg *config.LLMAdFilterConfig, httpClient *http.Client, logger *zap.Logger) llmProvider {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	return &openAIJudge{
		httpClient: httpClient,
		endpoint:   base + "/chat/completions",
		apiKey:     cfg.APIKey,
		model:      cfg.Model,
		maxChars:   cfg.MaxTextChars,
		timeout:    timeout,
		logger:     logger,
	}
}

type thinkingParam struct {
	Type string `json:"type"`
}

type openAIRequest struct {
	Model               string            `json:"model"`
	MaxTokens           int               `json:"max_tokens,omitempty"`
	MaxCompletionTokens int               `json:"max_completion_tokens,omitempty"`
	Temperature         *float64          `json:"temperature,omitempty"`
	Seed                *int              `json:"seed,omitempty"`
	Thinking            *thinkingParam    `json:"thinking,omitempty"`
	ResponseFormat      map[string]string `json:"response_format"`
	Messages            []openAIMessage   `json:"messages"`
}

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Refusal string `json:"refusal,omitempty"`
}

type openAIResponse struct {
	Choices []struct {
		Message      openAIMessage `json:"message"`
		FinishReason string        `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

// complete performs one model call over the provider's existing transport:
// same endpoint, auth, timeout and response-size limit. Empty, truncated or
// otherwise unusable model output returns an error wrapping
// errUnusableCompletion; transport/HTTP/API errors propagate as themselves.
func (j *openAIJudge) complete(ctx context.Context, request completionRequest) (string, error) {
	payload := openAIRequest{
		Model:          j.model,
		MaxTokens:      int(request.MaxTokens),
		ResponseFormat: map[string]string{"type": "json_object"},
		Messages: []openAIMessage{
			{Role: "system", Content: request.System},
			{Role: "user", Content: request.User},
		},
	}
	if !request.Session {
		seed, temperature := 0, 0.0
		payload.Seed, payload.Temperature = &seed, &temperature
		payload.Thinking = &thinkingParam{Type: "disabled"}
	} else if strings.HasPrefix(strings.ToLower(j.model), "deepseek-v4") || strings.HasPrefix(j.endpoint, "https://api.deepseek.com/") {
		payload.Thinking = &thinkingParam{Type: "disabled"}
	} else if strings.HasPrefix(j.endpoint, "https://api.openai.com/") {
		payload.MaxCompletionTokens, payload.MaxTokens = payload.MaxTokens, 0
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal openai request: %w", err)
	}

	callCtx, cancel := context.WithTimeout(ctx, j.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, j.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build openai request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+j.apiKey)

	resp, err := j.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("openai request: %w", err)
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read openai response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("openai http %d: %s", resp.StatusCode, string(rawBody))
	}

	var decoded openAIResponse
	if err := json.Unmarshal(rawBody, &decoded); err != nil {
		return "", fmt.Errorf("decode openai response: %w", err)
	}
	if decoded.Error != nil {
		return "", fmt.Errorf("openai error: %s (%s)", decoded.Error.Message, decoded.Error.Type)
	}
	if len(decoded.Choices) == 0 {
		return "", fmt.Errorf("openai response had no choices")
	}

	choice := decoded.Choices[0]
	if request.Session && (len(decoded.Choices) != 1 || choice.FinishReason != "stop" || choice.Message.Refusal != "") {
		return "", errUnusableCompletion
	}

	// Truncated response means the output is unreliable.
	if choice.FinishReason == "length" {
		return "", fmt.Errorf("openai response truncated by max_tokens: %w", errUnusableCompletion)
	}

	rawJSON := strings.TrimSpace(choice.Message.Content)
	if rawJSON == "" {
		return "", fmt.Errorf("openai empty message content (finish_reason %q): %w", choice.FinishReason, errUnusableCompletion)
	}

	return rawJSON, nil
}

// Judge classifies message text. The body path keeps its fail-open semantics:
// unusable completions (empty/truncated) yield Result{IsAd:false}, while
// other errors propagate.
func (j *openAIJudge) Judge(ctx context.Context, text string) (Result, error) {
	text = truncate(text, j.maxChars)

	rawJSON, err := j.complete(ctx, completionRequest{
		System:    systemPrompt,
		User:      text,
		Schema:    adVerdictSchema,
		MaxTokens: 256,
	})
	if err != nil {
		if errors.Is(err, errUnusableCompletion) {
			j.logger.Warn("llm ad judge (openai): unusable completion, treating as NORMAL",
				zap.String("model", j.model))
			return Result{IsAd: false}, nil
		}
		return Result{}, err
	}

	// Try structured JSON first (DeepSeek json_object and OpenAI json_schema both
	// produce valid JSON matching the format described in the system prompt).
	var vr verdictResponse
	if err := json.Unmarshal([]byte(rawJSON), &vr); err != nil {
		result := parseFreeTextVerdict(rawJSON)
		j.logger.Warn("llm ad judge (openai): failed to parse response JSON, fell back to free-text",
			zap.String("model", j.model),
			zap.String("raw", rawJSON),
			zap.Bool("is_ad", result.IsAd),
			zap.Error(err))
		return result, nil
	}

	if vr.Verdict == "AD" {
		return Result{IsAd: true, Reason: vr.Reason, Raw: rawJSON}, nil
	}
	return Result{IsAd: false, Raw: rawJSON}, nil
}

// JudgeProfile classifies a sender profile for profile-bait spam. Unlike the
// body path there is no truncation of the marshaled JSON input and no
// free-text fallback: the verdict must parse strictly against the input sent.
func (j *openAIJudge) JudgeProfile(ctx context.Context, input ProfileInput) (ProfileVerdict, error) {
	return runProfileJudge(ctx, input, j.complete)
}
