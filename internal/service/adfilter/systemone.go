package adfilter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/utils"
)

// System One's noul is a probability of true, not a generated answer.
// https://huggingface.co/docs/transformers/main/en/serve-cli/serving#v1systemone
type decisionClassifier struct {
	client                  *http.Client
	endpoint, apiKey, model string
}

func NewDecisionClassifier(baseURL, apiKey, model string, proxy *config.ProxyConfig) (SessionClassifier, error) {
	if baseURL == "" && apiKey == "" && model == "" {
		return nil, nil
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(model) == "" {
		return nil, errors.New("decision classifier requires an HTTP(S) base URL and a model")
	}
	if proxy == nil {
		proxy = &config.ProxyConfig{}
	}
	client, err := utils.CreateHTTPClientWithProxy(proxy)
	if err != nil {
		return nil, errors.New("invalid decision classifier proxy")
	}
	client.Timeout = 3 * time.Second
	client.CheckRedirect = preventSessionRedirect
	base := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
	return &decisionClassifier{client: client, endpoint: base + "/v1/systemone", apiKey: apiKey, model: model}, nil
}

func (c *decisionClassifier) Classify(ctx context.Context, in []byte) (SessionVerdict, error) {
	if !json.Valid(in) {
		return SessionVerdict{}, errUnusableCompletion
	}
	body, err := json.Marshal(map[string]any{
		"model":     c.model,
		"state":     string(in),
		"questions": map[string]any{"spam": map[string]string{"type": "noul", "instructions": spamQuestion}},
	})
	if err != nil {
		return SessionVerdict{}, errUnusableCompletion
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return SessionVerdict{}, errSessionProvider
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return SessionVerdict{}, sessionError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SessionVerdict{}, errSessionProvider
	}
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || ctx.Err() != nil {
		return SessionVerdict{}, sessionError(ctx, err)
	}
	var result struct {
		Answers struct {
			Spam struct {
				Type        string   `json:"type"`
				Probability *float64 `json:"noul"`
			} `json:"spam"`
		} `json:"answers"`
		Error any `json:"error"`
	}
	if len(raw) > limit || json.Unmarshal(raw, &result) != nil || result.Error != nil {
		return SessionVerdict{}, errUnusableCompletion
	}
	a := result.Answers.Spam
	if a.Type != "noul" || a.Probability == nil || *a.Probability < 0 || *a.Probability > 1 {
		return SessionVerdict{}, errUnusableCompletion
	}
	// Deliberately leave the middle band for second-stage review. These are
	// conservative routing thresholds, not claims about calibrated precision.
	switch {
	case *a.Probability >= 0.95:
		return SessionVerdict{Verdict: "AD", Reason: "decision_spam"}, nil
	case *a.Probability <= 0.05:
		return SessionVerdict{Verdict: "NORMAL"}, nil
	default:
		return SessionVerdict{Verdict: "UNCERTAIN", Reason: "insufficient_evidence"}, nil
	}
}
