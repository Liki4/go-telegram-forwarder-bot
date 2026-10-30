package adfilter

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// allWhitelistPhrases returns every phrase accepted by greeting_only_v1.
func allWhitelistPhrases() []string {
	return []string{
		"你好", "您好", "在吗", "有人吗", "有人在吗",
		"你好在吗", "你好有人吗", "哥", "哥在吗",
	}
}

func TestGreetingCandidate(t *testing.T) {
	zeroWidths := map[string]rune{
		"U+200B": '\u200b',
		"U+200C": '\u200c',
		"U+200D": '\u200d',
		"U+2060": '\u2060',
		"U+FEFF": '\ufeff',
	}

	tests := []struct {
		name      string
		messages  []ProfileMessage
		wantRule  string
		wantCand  bool
		checkText bool // verify original batch/text unchanged after call
	}{
		{
			name:     "four user examples",
			messages: []ProfileMessage{{ID: 1, Text: "你好"}, {ID: 2, Text: "在吗"}, {ID: 3, Text: "哥"}, {ID: 4, Text: "有人吗"}},
			wantRule: "greeting_only_v1",
			wantCand: true,
		},
		{
			name:     "single nil-ish batch",
			messages: nil,
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "empty batch",
			messages: []ProfileMessage{},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "blank message",
			messages: []ProfileMessage{{ID: 1, Text: "   "}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "greeting with media",
			messages: []ProfileMessage{{ID: 1, Text: "你好", HasMedia: true}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "whitespace variation",
			messages: []ProfileMessage{{ID: 1, Text: " 你 好 \t"}},
			wantRule: "greeting_only_v1",
			wantCand: true,
		},
		{
			name:     "punctuation variation",
			messages: []ProfileMessage{{ID: 1, Text: "你好？"}},
			wantRule: "greeting_only_v1",
			wantCand: true,
		},
		{
			name:     "fullwidth variation",
			messages: []ProfileMessage{{ID: 1, Text: "Ａ"}}, // fullwidth 'A' maps to 'A', not whitelisted
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "fullwidth question mark and comma strip to whitelisted",
			messages: []ProfileMessage{{ID: 1, Text: "在吗？"}},
			wantRule: "greeting_only_v1",
			wantCand: true,
		},
		{
			name:     "fullwidth ascii inside word",
			messages: []ProfileMessage{{ID: 1, Text: "你好，"}},
			wantRule: "greeting_only_v1",
			wantCand: true,
		},
		{
			name:     "emoji prevents match",
			messages: []ProfileMessage{{ID: 1, Text: "你好😀"}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "unknown control prevents match",
			messages: []ProfileMessage{{ID: 1, Text: "你好\u0001"}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "non whitelisted phrase",
			messages: []ProfileMessage{{ID: 1, Text: "谢谢"}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "received phrase",
			messages: []ProfileMessage{{ID: 1, Text: "收到了"}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "config question",
			messages: []ProfileMessage{{ID: 1, Text: "怎么配置"}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "mixed greeting and non greeting",
			messages: []ProfileMessage{{ID: 1, Text: "你好"}, {ID: 2, Text: "Docker 怎么配置？"}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "greeting plus question sentence",
			messages: []ProfileMessage{{ID: 1, Text: "你好，我想问配置问题"}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:     "both whitelisted phrases",
			messages: []ProfileMessage{{ID: 1, Text: "你好"}, {ID: 2, Text: "有人在吗"}},
			wantRule: "greeting_only_v1",
			wantCand: true,
		},
		{
			name:     "too many runes",
			messages: []ProfileMessage{{ID: 1, Text: strings.Repeat("哥", 33)}},
			wantRule: "",
			wantCand: false,
		},
		{
			name:      "input mutation check",
			messages:  []ProfileMessage{{ID: 1, Text: " 你好 "}},
			wantRule:  "greeting_only_v1",
			wantCand:  true,
			checkText: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := make([]ProfileMessage, len(tt.messages))
			copy(original, tt.messages)

			gotRule, gotCand := GreetingCandidate(tt.messages)

			if gotCand != tt.wantCand {
				t.Errorf("GreetingCandidate() candidate = %v, want %v", gotCand, tt.wantCand)
			}
			if gotRule != tt.wantRule {
				t.Errorf("GreetingCandidate() rule = %q, want %q", gotRule, tt.wantRule)
			}
			if tt.checkText && len(tt.messages) > 0 {
				for i := range tt.messages {
					if tt.messages[i] != original[i] {
						t.Errorf("input mutated: message %d = %+v, want %+v", i, tt.messages[i], original[i])
					}
				}
			}
		})
	}

	// Every whitelist phrase must be accepted on its own and mixed.
	for _, phrase := range allWhitelistPhrases() {
		rule, cand := GreetingCandidate([]ProfileMessage{{ID: 1, Text: phrase}})
		if !cand || rule != "greeting_only_v1" {
			t.Errorf("whitelist phrase %q: candidate = %v, rule = %q, want true/greeting_only_v1", phrase, cand, rule)
		}
	}
	for _, phrase := range allWhitelistPhrases() {
		rule, cand := GreetingCandidate([]ProfileMessage{{ID: 1, Text: "你好"}, {ID: 2, Text: phrase}})
		if !cand || rule != "greeting_only_v1" {
			t.Errorf("whitelist phrase %q in pair: candidate = %v, rule = %q, want true/greeting_only_v1", phrase, cand, rule)
		}
	}

	// Each listed zero-width codepoint is stripped.
	for name, zw := range zeroWidths {
		rule, cand := GreetingCandidate([]ProfileMessage{{ID: 1, Text: string(zw) + "你好"}})
		if !cand || rule != "greeting_only_v1" {
			t.Errorf("zero-width %s: candidate = %v, rule = %q, want true/greeting_only_v1", name, cand, rule)
		}
	}

	// Fullwidth ASCII (U+FF01..U+FF5E) maps to ASCII: fullwidth digits become
	// digits, so a digit-containing message must stay non-matching.
	rule, cand := GreetingCandidate([]ProfileMessage{{ID: 1, Text: "１２"}}) // '１２' -> "12"
	if cand || rule != "" {
		t.Errorf("fullwidth digits: candidate = %v, rule = %q, want false/empty", cand, rule)
	}
}

func TestGreetingCandidateRuneBoundary(t *testing.T) {
	// The length gate applies to the normalized text, so padding that
	// normalization strips must not count toward the limit: 32 surviving
	// runes are still within the gate even though the raw string is longer.
	atLimit := "  " + strings.Repeat("哥", 32) + "！"
	if got := utf8.RuneCountInString(normalizeGreetingText(atLimit)); got != 32 {
		t.Fatalf("normalized rune count = %d, want 32", got)
	}

	// 33 surviving runes must fail the length gate regardless of content:
	// normalizeGreetingText must not drop any of these runes.
	over := strings.Repeat("哥", 33)
	if got := utf8.RuneCountInString(normalizeGreetingText(over)); got != 33 {
		t.Fatalf("normalized rune count = %d, want 33", got)
	}
	if rule, cand := GreetingCandidate([]ProfileMessage{{ID: 1, Text: over}}); cand || rule != "" {
		t.Errorf("33 normalized runes: candidate = %v, rule = %q, want false/empty", cand, rule)
	}
	// Even a whitelisted prefix cannot rescue an over-limit text.
	overWithGreeting := "你好" + strings.Repeat("哥", 32)
	if got := utf8.RuneCountInString(normalizeGreetingText(overWithGreeting)); got != 34 {
		t.Fatalf("normalized rune count = %d, want 34", got)
	}
	if rule, cand := GreetingCandidate([]ProfileMessage{{ID: 1, Text: overWithGreeting}}); cand || rule != "" {
		t.Errorf("34 normalized runes with greeting prefix: candidate = %v, rule = %q, want false/empty", cand, rule)
	}
}

func TestProfileLookupError(t *testing.T) {
	inner := errors.New("telebot: flood wait 420s")
	err := &ProfileLookupError{Err: inner, RetryAfter: 420 * time.Second}

	if got := err.Error(); got != "profile lookup failed" {
		t.Errorf("Error() = %q, want fixed safe message", got)
	}
	if !errors.Is(err, inner) {
		t.Errorf("errors.Is(wrapper, inner) = false, want true")
	}
	var target *ProfileLookupError
	if !errors.As(err, &target) {
		t.Errorf("errors.As(err, *ProfileLookupError) = false, want true")
	}
}

func TestProfileStatusConstants(t *testing.T) {
	want := map[string]string{
		ProfileStatusReady:           "ready",
		ProfileStatusEmpty:           "empty",
		ProfileStatusUnavailable:     "unavailable",
		ProfileStatusRateLimited:     "rate_limited",
		ProfileStatusBudgetExhausted: "budget_exhausted",
	}
	for constVal, literal := range want {
		if constVal != literal {
			t.Errorf("status constant = %q, want %q", constVal, literal)
		}
	}
}
