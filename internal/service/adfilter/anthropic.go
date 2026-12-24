package adfilter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go-telegram-forwarder-bot/internal/config"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"go.uber.org/zap"
)

// adVerdictSchema constrains the model to output a structured JSON verdict.
// The BetaJSONSchemaOutputFormat helper strips unsupported JSON Schema keywords
// so the schema sent to the API is always compatible.
var adVerdictSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"verdict": map[string]any{
			"type":        "string",
			"enum":        []string{"AD", "NORMAL"},
			"description": "AD if the text is unsolicited advertising/promotion, NORMAL otherwise",
		},
		"reason": map[string]any{
			"type":        "string",
			"description": "One short sentence (<=10 words) explaining why it is AD; empty string when NORMAL",
		},
	},
	"required":             []string{"verdict", "reason"},
	"additionalProperties": false,
}

// verdictResponse is the structured JSON the model returns.
type verdictResponse struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
}

type anthropicJudge struct {
	client   anthropic.Client
	model    string
	maxChars int
	timeout  time.Duration
	logger   *zap.Logger
}

func newAnthropicJudge(cfg *config.LLMAdFilterConfig, httpClient *http.Client, logger *zap.Logger) (llmProvider, error) {
	opts := []option.RequestOption{
		option.WithAPIKey(cfg.APIKey),
		option.WithHTTPClient(httpClient),
	}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}

	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	return &anthropicJudge{
		client:   anthropic.NewClient(opts...),
		model:    cfg.Model,
		maxChars: cfg.MaxTextChars,
		timeout:  timeout,
		logger:   logger,
	}, nil
}

// complete performs one model call over the provider's existing SDK transport
// (Beta.Messages.New, same client config and timeout). Empty, truncated,
// refused or text-less output returns an error wrapping
// errUnusableCompletion; SDK/HTTP/API errors propagate as themselves.
func (j *anthropicJudge) complete(ctx context.Context, request completionRequest) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, j.timeout)
	defer cancel()

	params := anthropic.BetaMessageNewParams{
		Model:        anthropic.Model(j.model),
		MaxTokens:    request.MaxTokens,
		OutputFormat: anthropic.BetaJSONSchemaOutputFormat(request.Schema),
		System: []anthropic.BetaTextBlockParam{{
			Text: request.System,
		}},
		Messages: []anthropic.BetaMessageParam{
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(request.User)),
		},
	}
	if !request.Session {
		params.Temperature = anthropic.Float(0)
		params.Thinking.OfDisabled = &anthropic.BetaThinkingConfigDisabledParam{}
	}
	resp, err := j.client.Beta.Messages.New(callCtx, params)
	if err != nil {
		return "", fmt.Errorf("anthropic messages.new: %w", err)
	}
	if request.Session && resp.StopReason != anthropic.BetaStopReasonEndTurn {
		return "", errUnusableCompletion
	}

	// Truncated response means the output is unreliable.
	if resp.StopReason == anthropic.BetaStopReasonMaxTokens {
		return "", fmt.Errorf("anthropic response truncated by max_tokens: %w", errUnusableCompletion)
	}

	// Model refused the request.
	if resp.StopReason == anthropic.BetaStopReasonRefusal {
		return "", fmt.Errorf("anthropic model refused: %w", errUnusableCompletion)
	}

	// Extract the JSON text block.
	var rawJSON string
	for _, block := range resp.Content {
		if tb, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			if request.Session && (rawJSON != "" || tb.Text == "") {
				return "", errUnusableCompletion
			}
			rawJSON = tb.Text
			if !request.Session {
				break
			}
		}
	}
	if rawJSON == "" {
		return "", fmt.Errorf("anthropic no text block in response (stop_reason %q): %w", resp.StopReason, errUnusableCompletion)
	}

	return rawJSON, nil
}

// Judge classifies message text. The body path keeps its fail-open semantics:
// unusable completions (truncated/refused/no text) yield Result{IsAd:false},
// while other errors propagate.
func (j *anthropicJudge) Judge(ctx context.Context, text string) (Result, error) {
	text = truncate(text, j.maxChars)

	rawJSON, err := j.complete(ctx, completionRequest{
		System:    systemPrompt,
		User:      text,
		Schema:    adVerdictSchema,
		MaxTokens: 1024,
	})
	if err != nil {
		if errors.Is(err, errUnusableCompletion) {
			j.logger.Warn("llm ad judge: unusable completion, treating as NORMAL",
				zap.String("model", j.model))
			return Result{IsAd: false}, nil
		}
		return Result{}, err
	}

	// Try structured JSON first.
	var vr verdictResponse
	if err := json.Unmarshal([]byte(rawJSON), &vr); err != nil {
		// Fall back to free-text parsing for models/gateways that don't
		// support structured output (e.g. DeepSeek via proxy).
		result := parseFreeTextVerdict(rawJSON)
		j.logger.Warn("llm ad judge: failed to parse response JSON, fell back to free-text",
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
func (j *anthropicJudge) JudgeProfile(ctx context.Context, input ProfileInput) (ProfileVerdict, error) {
	return runProfileJudge(ctx, input, j.complete)
}
