package adfilter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// errUnusableCompletion marks model responses that cannot be trusted as a
// verdict: empty, truncated, refused or otherwise unusable output. Transport,
// HTTP and API errors are NOT wrapped in this error — they propagate as
// themselves.
var errUnusableCompletion = errors.New("unusable model completion")

// completionRequest is the provider-independent shape of one model call: a
// system prompt, a user message, a JSON schema constraining the output and a
// max_tokens budget. Body and profile judging differ only in these values.
type completionRequest struct {
	System    string
	User      string
	Schema    map[string]any
	MaxTokens int64
	Session   bool // v2 only: strict stop checks and provider-specific wire options
}

// completionFunc abstracts one concrete model call. Implementations reuse
// the provider's existing endpoint, auth, timeout and response-size limit.
type completionFunc func(context.Context, completionRequest) (string, error)

// runProfileJudge drives the profile-bait classification over any provider
// completion function. The input is marshaled to JSON and sent whole — no
// maxChars truncation and no free-text fallback: the verdict must come back
// as strict JSON validated by ParseProfileVerdict against the input sent.
// Profile requests and content are never logged here.
func runProfileJudge(ctx context.Context, input ProfileInput, complete completionFunc) (ProfileVerdict, error) {
	encoded, err := json.Marshal(input)
	if err != nil {
		return ProfileVerdict{}, fmt.Errorf("profile judge: marshal input: %w", err)
	}

	raw, err := complete(ctx, completionRequest{
		System:    profilePrompt,
		User:      string(encoded),
		Schema:    profileVerdictSchema,
		MaxTokens: 1024,
	})
	if err != nil {
		return ProfileVerdict{}, err
	}

	return ParseProfileVerdict(raw, input)
}
