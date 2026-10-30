package adfilter

import (
	"strings"
	"unicode"
)

// greetingCandidateRule is the candidate-rule identifier emitted when a batch
// qualifies for the profile-bait fast path.
const greetingCandidateRule = "greeting_only_v1"

// greetingWhitelist is the closed set of exact normalized texts accepted by
// greeting_only_v1. Match is exact equality after normalization — no
// substring or prefix checks, so similar-looking phrases (e.g. 你好，我想问配置问题)
// never pass.
var greetingWhitelist = map[string]struct{}{
	"你好":    {},
	"您好":    {},
	"在吗":    {},
	"有人吗":   {},
	"有人在吗":  {},
	"你好在吗":  {},
	"你好有人吗": {},
	"哥":     {},
	"哥在吗":   {},
}

// greetingMaxRunes bounds normalized message length. Longer texts are
// conversation, not a bare greeting, and skip the fast path.
const greetingMaxRunes = 32

// GreetingCandidate reports whether every message in the batch is a bare
// greeting from the closed whitelist (rule greeting_only_v1). A qualifying
// batch may then be combined with the sender's profile bio for the
// profile-bait check. Pure function: inputs are never mutated.
func GreetingCandidate(messages []ProfileMessage) (rule string, candidate bool) {
	if len(messages) == 0 {
		return "", false
	}
	for _, msg := range messages {
		if msg.HasMedia {
			return "", false
		}
		normalized := normalizeGreetingText(msg.Text)
		if len([]rune(normalized)) > greetingMaxRunes {
			return "", false
		}
		if _, ok := greetingWhitelist[normalized]; !ok {
			return "", false
		}
	}
	return greetingCandidateRule, true
}

// normalizeGreetingText strips noise from a greeting: fullwidth ASCII
// (U+FF01..U+FF5E), any Unicode whitespace, the listed zero-width
// joiners/BOM, and greeting punctuation. All other runes — including emoji
// and unknown control characters — are preserved so exact whitelist match
// fails for anything but a bare greeting.
func normalizeGreetingText(s string) string {
	normalized := strings.Map(func(r rune) rune {
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		}
		switch r {
		case 0x200B, 0x200C, 0x200D, 0x2060, 0xFEFF,
			'?', '!', ',', '.', '。', '、':
			return -1
		}
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	return normalized
}
