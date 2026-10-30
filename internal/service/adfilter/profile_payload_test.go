package adfilter

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// --- shared fixtures ---

func baseSender() SenderSnapshot {
	return SenderSnapshot{
		DisplayName: "John Smith",
		Username:    "johnsmith",
		Eligible:    true,
	}
}

func baseBio() BioSnapshot {
	return BioSnapshot{
		Bio:    "Buy my product now, cheap prices",
		Status: ProfileStatusReady,
	}
}

func greetings(n int) []ProfileMessage {
	msgs := make([]ProfileMessage, 0, n)
	for i := 0; i < n; i++ {
		msgs = append(msgs, ProfileMessage{ID: int64(i + 1), Text: "你好"})
	}
	return msgs
}

func combinedMessageRunes(msgs []string) int {
	total := 0
	for _, m := range msgs {
		total += len([]rune(m))
	}
	return total
}

func payloadKeys(t *testing.T, in ProfileInput) (top map[string]json.RawMessage, sender map[string]json.RawMessage) {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal ProfileInput: %v", err)
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal top-level: %v", err)
	}
	if err := json.Unmarshal(top["sender_profile"], &sender); err != nil {
		t.Fatalf("unmarshal sender_profile: %v", err)
	}
	return top, sender
}

func adInput() ProfileInput {
	return ProfileInput{
		Messages:      []string{"你好", "想推广产品"},
		TotalMessages: 2,
		Sender: ProfileFields{
			DisplayName: "John Smith",
			Username:    "johnsmith",
			Bio:         "Buy my product now",
			BioStatus:   ProfileStatusReady,
		},
	}
}

// --- builder tests ---

func TestProfilePayloadBounds(t *testing.T) {
	t.Run("clips count and combined budget, JSON stays valid", func(t *testing.T) {
		longName := strings.Repeat("名", 500)
		longBio := strings.Repeat("告", 5000)
		sender := SenderSnapshot{DisplayName: longName, Username: strings.Repeat("u", 100), Eligible: true}
		bio := BioSnapshot{Bio: longBio, Status: ProfileStatusReady}

		in := BuildProfileInput(greetings(60), sender, bio, 5)

		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var round ProfileInput
		if err := json.Unmarshal(raw, &round); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if round.TotalMessages != 60 {
			t.Errorf("TotalMessages = %d, want 60 (original count)", round.TotalMessages)
		}
		if got := combinedMessageRunes(round.Messages); got > 5 {
			t.Errorf("combined message runes = %d, want <= 5", got)
		}
		if !round.MessagesTruncated {
			t.Errorf("MessagesTruncated = false, want true (60 messages, tiny budget)")
		}
		if n := len([]rune(round.Sender.DisplayName)); n > 128 {
			t.Errorf("display_name runes = %d, want <= 128", n)
		}
		if n := len([]rune(round.Sender.Username)); n > 64 {
			t.Errorf("username runes = %d, want <= 64", n)
		}
		if n := len([]rune(round.Sender.Bio)); n > 1024 {
			t.Errorf("bio runes = %d, want <= 1024", n)
		}
		if round.Sender.Bio == "" {
			t.Errorf("ready bio dropped")
		}
		if round.Sender.BioStatus != ProfileStatusReady {
			t.Errorf("bio_status = %q, want %q", round.Sender.BioStatus, ProfileStatusReady)
		}
	})

	t.Run("UTF-8 rune-aware limits, no broken runes", func(t *testing.T) {
		text := strings.Repeat("世", 300)     // 3 bytes per rune
		longBio := strings.Repeat("世", 2000) // 3 bytes per rune, over the 1024 limit
		sender := SenderSnapshot{DisplayName: text, Username: text, Eligible: true}
		bio := BioSnapshot{Bio: longBio, Status: ProfileStatusReady}
		msgs := []ProfileMessage{{ID: 1, Text: text}}

		in := BuildProfileInput(msgs, sender, bio, 10)

		if got := []rune(in.Sender.DisplayName); len(got) != 128 {
			t.Errorf("display_name runes = %d, want 128", len(got))
		}
		if got := []rune(in.Sender.Username); len(got) != 64 {
			t.Errorf("username runes = %d, want 64", len(got))
		}
		if got := []rune(in.Sender.Bio); len(got) != 1024 {
			t.Errorf("bio runes = %d, want 1024", len(got))
		}
		if got := []rune(in.Messages[0]); len(got) != 10 {
			t.Errorf("message runes = %d, want 10", len(got))
		}
		if !strings.HasPrefix(text, string([]rune(in.Messages[0]))) {
			t.Errorf("truncated message lost prefix")
		}
	})

	t.Run("positive huge budget caps at 2000", func(t *testing.T) {
		msgs := []ProfileMessage{{ID: 1, Text: strings.Repeat("字", 3000)}}
		in := BuildProfileInput(msgs, baseSender(), baseBio(), 100000)
		if got := combinedMessageRunes(in.Messages); got != 2000 {
			t.Errorf("combined runes = %d, want 2000", got)
		}
		if !in.MessagesTruncated {
			t.Errorf("MessagesTruncated = false, want true")
		}
	})

	t.Run("zero and negative maxChars mean 500", func(t *testing.T) {
		msgs := []ProfileMessage{{ID: 1, Text: strings.Repeat("字", 600)}}
		for _, maxChars := range []int{0, -1, -100} {
			in := BuildProfileInput(msgs, baseSender(), baseBio(), maxChars)
			if got := combinedMessageRunes(in.Messages); got != 500 {
				t.Errorf("maxChars=%d: combined runes = %d, want 500", maxChars, got)
			}
			if !in.MessagesTruncated {
				t.Errorf("maxChars=%d: MessagesTruncated = false, want true", maxChars)
			}
		}
	})

	t.Run("at most 50 message entries", func(t *testing.T) {
		in := BuildProfileInput(greetings(60), baseSender(), baseBio(), 2000)
		if len(in.Messages) != 50 {
			t.Errorf("len(Messages) = %d, want 50", len(in.Messages))
		}
		if !in.MessagesTruncated {
			t.Errorf("MessagesTruncated = false, want true (10 omitted)")
		}
		if in.TotalMessages != 60 {
			t.Errorf("TotalMessages = %d, want 60", in.TotalMessages)
		}
	})

	t.Run("exact 51 messages: 50 retained and flagged", func(t *testing.T) {
		in := BuildProfileInput(greetings(51), baseSender(), baseBio(), 2000)
		if len(in.Messages) != 50 {
			t.Errorf("len(Messages) = %d, want 50", len(in.Messages))
		}
		if !in.MessagesTruncated {
			t.Errorf("MessagesTruncated = false, want true (1 message omitted)")
		}
		if in.TotalMessages != 51 {
			t.Errorf("TotalMessages = %d, want 51", in.TotalMessages)
		}
	})

	t.Run("exact limits produce no false truncated", func(t *testing.T) {
		// 50 messages x 10 runes = exactly the 500 default budget.
		msgs := make([]ProfileMessage, 50)
		for i := range msgs {
			msgs[i] = ProfileMessage{ID: int64(i + 1), Text: strings.Repeat("字", 10)}
		}
		sender := SenderSnapshot{
			DisplayName: strings.Repeat("n", 128),
			Username:    strings.Repeat("u", 64),
			Eligible:    true,
		}
		bio := BioSnapshot{Bio: strings.Repeat("b", 1024), Status: ProfileStatusReady}

		in := BuildProfileInput(msgs, sender, bio, 500)

		if in.MessagesTruncated {
			t.Errorf("MessagesTruncated = true, want false at exact limits")
		}
		if len(in.Messages) != 50 {
			t.Errorf("len(Messages) = %d, want 50", len(in.Messages))
		}
		if got := combinedMessageRunes(in.Messages); got != 500 {
			t.Errorf("combined runes = %d, want 500", got)
		}
		if in.Sender.DisplayName != sender.DisplayName {
			t.Errorf("display_name changed at exact limit")
		}
		if in.Sender.Username != sender.Username {
			t.Errorf("username changed at exact limit")
		}
		if in.Sender.Bio != bio.Bio {
			t.Errorf("bio changed at exact limit")
		}
	})

	t.Run("unready bio text dropped, status retained", func(t *testing.T) {
		for _, status := range []string{
			ProfileStatusEmpty,
			ProfileStatusUnavailable,
			ProfileStatusRateLimited,
			ProfileStatusBudgetExhausted,
			"weird_status",
		} {
			bio := BioSnapshot{Bio: "some bio text", Status: status}
			in := BuildProfileInput(greetings(1), baseSender(), bio, 100)
			if in.Sender.Bio != "" {
				t.Errorf("status %q: Bio = %q, want empty", status, in.Sender.Bio)
			}
			if in.Sender.BioStatus != status {
				t.Errorf("status %q: BioStatus = %q, want retained", status, in.Sender.BioStatus)
			}
		}
	})

	t.Run("no mutation of original inputs", func(t *testing.T) {
		msgs := greetings(60)
		msgs[0].Text = strings.Repeat("字", 600)
		msgs[1].HasMedia = true
		msgsCopy := make([]ProfileMessage, len(msgs))
		copy(msgsCopy, msgs)
		sender := SenderSnapshot{DisplayName: strings.Repeat("名", 500), Username: "orig", Eligible: true}
		senderCopy := sender
		bio := BioSnapshot{Bio: strings.Repeat("告", 5000), Status: ProfileStatusReady}
		bioCopy := bio

		BuildProfileInput(msgs, sender, bio, 3)

		for i := range msgs {
			if msgs[i] != msgsCopy[i] {
				t.Errorf("messages[%d] mutated", i)
			}
		}
		if sender != senderCopy {
			t.Errorf("sender mutated")
		}
		if bio != bioCopy {
			t.Errorf("bio mutated")
		}
	})

	t.Run("empty messages serialize as [] not null", func(t *testing.T) {
		in := BuildProfileInput(nil, baseSender(), baseBio(), 100)
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(raw), `"messages":[]`) {
			t.Errorf("messages not serialized as []: %s", raw)
		}
	})

	t.Run("wire JSON has only the agreed keys", func(t *testing.T) {
		msgs := []ProfileMessage{{ID: 42, Text: "你好", HasMedia: true}}
		in := BuildProfileInput(msgs, baseSender(), baseBio(), 100)

		top, sender := payloadKeys(t, in)

		wantTop := map[string]bool{"messages": true, "total_messages": true, "messages_truncated": true, "sender_profile": true}
		for k := range top {
			if !wantTop[k] {
				t.Errorf("unexpected top-level key %q", k)
			}
		}
		wantSender := map[string]bool{"display_name": true, "username": true, "bio": true, "bio_status": true}
		for k := range sender {
			if !wantSender[k] {
				t.Errorf("unexpected sender key %q", k)
			}
		}
		for k := range wantTop {
			if _, ok := top[k]; !ok {
				t.Errorf("missing top-level key %q", k)
			}
		}
		for k := range wantSender {
			if _, ok := sender[k]; !ok {
				t.Errorf("missing sender key %q", k)
			}
		}
	})

	t.Run("builder makes no ad decision, caller uses full batch", func(t *testing.T) {
		// Caller tests candidacy on the full original batch; a substantive
		// message beyond the clip window must still disqualify it even though
		// the payload may contain only greetings.
		msgs := greetings(60)
		msgs = append(msgs, ProfileMessage{ID: 61, Text: "我想问配置问题"})

		in := BuildProfileInput(msgs, baseSender(), baseBio(), 2000)
		for _, m := range in.Messages {
			if m != "你好" {
				t.Fatalf("payload unexpectedly contains non-greeting %q", m)
			}
		}
		if _, candidate := GreetingCandidate(msgs); candidate {
			t.Errorf("full batch with substantive message flagged candidate")
		}
	})
}

// --- parser tests ---

func TestParseProfileVerdict(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		input   *ProfileInput
		wantErr bool
	}{
		{
			name: "valid AD quoting display_name",
			raw:  `{"verdict":"AD","reason":"sends ads","evidence":[{"source":"display_name","quote":"John Sm"}]}`,
		},
		{
			name: "valid AD quoting username",
			raw:  `{"verdict":"AD","reason":"sends ads","evidence":[{"source":"username","quote":"johns"}]}`,
		},
		{
			name: "valid AD quoting bio",
			raw:  `{"verdict":"AD","reason":"sends ads","evidence":[{"source":"bio","quote":"my product"}]}`,
		},
		{
			name: "valid NORMAL with empty reason and empty evidence array",
			raw:  `{"verdict":"NORMAL","reason":"","evidence":[]}`,
		},
		{
			name:    "missing verdict",
			raw:     `{"reason":"x","evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "missing reason",
			raw:     `{"verdict":"AD","evidence":[{"source":"display_name","quote":"John"}]}`,
			wantErr: true,
		},
		{
			name:    "missing evidence",
			raw:     `{"verdict":"AD","reason":"sends ads"}`,
			wantErr: true,
		},
		{
			name:    "null verdict",
			raw:     `{"verdict":null,"reason":"x","evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "null reason",
			raw:     `{"verdict":"AD","reason":null,"evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "null evidence",
			raw:     `{"verdict":"AD","reason":"x","evidence":null}`,
			wantErr: true,
		},
		{
			name:    "null evidence element quote",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"display_name","quote":null}]}`,
			wantErr: true,
		},
		{
			name:    "null evidence element source",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":null,"quote":"John"}]}`,
			wantErr: true,
		},
		{
			name:    "missing evidence element quote",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"display_name"}]}`,
			wantErr: true,
		},
		{
			name:    "missing evidence element source",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"quote":"John"}]}`,
			wantErr: true,
		},
		{
			name:    "unknown top-level key",
			raw:     `{"verdict":"AD","reason":"x","evidence":[],"extra":1}`,
			wantErr: true,
		},
		{
			name:    "unknown key inside evidence element",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"display_name","quote":"John","weight":2}]}`,
			wantErr: true,
		},
		{
			name:    "null top-level JSON",
			raw:     `null`,
			wantErr: true,
		},
		{
			name:    "array top-level JSON",
			raw:     `[{"verdict":"AD"}]`,
			wantErr: true,
		},
		{
			name:    "string top-level JSON",
			raw:     `"AD"`,
			wantErr: true,
		},
		{
			name:    "invalid enum value",
			raw:     `{"verdict":"MAYBE","reason":"x","evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "case-sensitive verdict",
			raw:     `{"verdict":"ad","reason":"x","evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "AD with blank reason",
			raw:     `{"verdict":"AD","reason":"   ","evidence":[{"source":"display_name","quote":"John"}]}`,
			wantErr: true,
		},
		{
			name:    "AD with empty evidence array",
			raw:     `{"verdict":"AD","reason":"x","evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "AD with blank quote",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"display_name","quote":"  "}]}`,
			wantErr: true,
		},
		{
			name:    "AD with unknown evidence source",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"profile","quote":"John"}]}`,
			wantErr: true,
		},
		{
			name: "AD with messages evidence source rejected even though quote matches a message",
			raw:  `{"verdict":"AD","reason":"x","evidence":[{"source":"messages","quote":"想推广产品"}]}`,
			input: func() *ProfileInput {
				in := adInput()
				in.Messages = []string{"你好", "想推广产品"}
				return &in
			}(),
			wantErr: true,
		},
		{
			name:    "AD with message evidence source rejected",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"message","quote":"你好"}]}`,
			wantErr: true,
		},
		{
			name:    "AD with text evidence source rejected",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"text","quote":"你好"}]}`,
			wantErr: true,
		},
		{
			name:    "AD quote not in input",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"display_name","quote":"不存在的文字"}]}`,
			wantErr: true,
		},
		{
			name:    "AD quote not substring of claimed source field",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"username","quote":"John"}]}`,
			wantErr: true,
		},
		{
			name: "unavailable bio evidence",
			raw:  `{"verdict":"AD","reason":"x","evidence":[{"source":"bio","quote":"my product"}]}`,
			input: func() *ProfileInput {
				in := adInput()
				in.Sender.Bio = ""
				in.Sender.BioStatus = ProfileStatusUnavailable
				return &in
			}(),
			wantErr: true,
		},
		{
			name: "empty bio evidence",
			raw:  `{"verdict":"AD","reason":"x","evidence":[{"source":"bio","quote":""}]}`,
			input: func() *ProfileInput {
				in := adInput()
				in.Sender.Bio = ""
				in.Sender.BioStatus = ProfileStatusEmpty
				return &in
			}(),
			wantErr: true,
		},
		{
			name: "quote of bio text when bio unready",
			raw:  `{"verdict":"AD","reason":"x","evidence":[{"source":"bio","quote":"product"}]}`,
			input: func() *ProfileInput {
				in := adInput()
				in.Sender.Bio = ""
				in.Sender.BioStatus = ProfileStatusRateLimited
				return &in
			}(),
			wantErr: true,
		},
		{
			// Bio text present but status not ready: rejection must come from
			// the status guard, not from an empty Bio field.
			name: "matching quote retained but bio status not ready",
			raw:  `{"verdict":"AD","reason":"x","evidence":[{"source":"bio","quote":"product"}]}`,
			input: func() *ProfileInput {
				in := adInput()
				in.Sender.Bio = "product"
				in.Sender.BioStatus = ProfileStatusRateLimited
				return &in
			}(),
			wantErr: true,
		},
		{
			name:    "NORMAL with nonempty reason",
			raw:     `{"verdict":"NORMAL","reason":"looks fine","evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "NORMAL with whitespace-only reason",
			raw:     `{"verdict":"NORMAL","reason":"   ","evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "NORMAL with evidence",
			raw:     `{"verdict":"NORMAL","reason":"","evidence":[{"source":"display_name","quote":"John"}]}`,
			wantErr: true,
		},
		{
			name:    "NORMAL missing evidence",
			raw:     `{"verdict":"NORMAL","reason":""}`,
			wantErr: true,
		},
		{
			name:    "NORMAL null evidence",
			raw:     `{"verdict":"NORMAL","reason":"","evidence":null}`,
			wantErr: true,
		},
		{
			name:    "empty input string",
			raw:     ``,
			wantErr: true,
		},
		{
			name:    "whitespace-only input",
			raw:     `   `,
			wantErr: true,
		},
		{
			name:    "invalid JSON",
			raw:     `{"verdict":"AD",`,
			wantErr: true,
		},
		{
			name:    "free text AD",
			raw:     `AD: this is spam`,
			wantErr: true,
		},
		{
			name:    "ADVICE free text",
			raw:     `ADVICE`,
			wantErr: true,
		},
		{
			name:    "JSON with ADVICE verdict",
			raw:     `{"verdict":"ADVICE","reason":"x","evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "two concatenated JSON objects",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"display_name","quote":"John"}]}{"verdict":"NORMAL","reason":"","evidence":[]}`,
			wantErr: true,
		},
		{
			name:    "trailing junk after valid JSON",
			raw:     `{"verdict":"AD","reason":"x","evidence":[{"source":"display_name","quote":"John"}]} trailing`,
			wantErr: true,
		},
		{
			name: "whitespace around valid JSON accepted",
			raw:  "\n\t {\"verdict\":\"NORMAL\",\"reason\":\"\",\"evidence\":[]}\n ",
		},
		{
			name:    "markdown fenced JSON",
			raw:     "```json\n{\"verdict\":\"NORMAL\",\"reason\":\"\",\"evidence\":[]}\n```",
			wantErr: true,
		},
		{
			name:    "valid JSON value but not an object",
			raw:     `42`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := adInput()
			if tt.input != nil {
				input = *tt.input
			}
			verdict, err := ParseProfileVerdict(tt.raw, input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseProfileVerdict(%q) succeeded with %+v, want error", tt.raw, verdict)
				}
				if !reflect.DeepEqual(verdict, ProfileVerdict{}) {
					t.Errorf("error case returned partial verdict %+v, want zero value", verdict)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseProfileVerdict(%q) unexpected error: %v", tt.raw, err)
			}
			if verdict.Verdict != "AD" && verdict.Verdict != "NORMAL" {
				t.Errorf("verdict = %q, want AD or NORMAL", verdict.Verdict)
			}
		})
	}
}

func TestParseProfileVerdictParsedFields(t *testing.T) {
	raw := `{"verdict":"AD","reason":"promo spam","evidence":[{"source":"display_name","quote":"John Sm"},{"source":"bio","quote":"product"}]}`
	v, err := ParseProfileVerdict(raw, adInput())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v.Verdict != "AD" {
		t.Errorf("Verdict = %q, want AD", v.Verdict)
	}
	if v.Reason != "promo spam" {
		t.Errorf("Reason = %q, want %q", v.Reason, "promo spam")
	}
	if len(v.Evidence) != 2 {
		t.Fatalf("len(Evidence) = %d, want 2", len(v.Evidence))
	}
	if v.Evidence[0].Source != "display_name" || v.Evidence[0].Quote != "John Sm" {
		t.Errorf("evidence[0] = %+v", v.Evidence[0])
	}
	if v.Evidence[1].Source != "bio" || v.Evidence[1].Quote != "product" {
		t.Errorf("evidence[1] = %+v", v.Evidence[1])
	}
}

func TestParseProfileVerdictEvidenceCheckedAgainstSentInput(t *testing.T) {
	// A quote of text clipped away by the builder must be rejected: evidence
	// is validated against the bounded fields actually sent.
	sender := SenderSnapshot{DisplayName: strings.Repeat("名", 500), Username: strings.Repeat("u", 100), Eligible: true}
	bio := BioSnapshot{Bio: strings.Repeat("告", 5000), Status: ProfileStatusReady}
	built := BuildProfileInput([]ProfileMessage{{ID: 1, Text: strings.Repeat("字", 10)}}, sender, bio, 2)

	// Substring of the bounded display_name is accepted.
	nameRaw := `{"verdict":"AD","reason":"x","evidence":[{"source":"display_name","quote":"名名名"}]}`
	if _, err := ParseProfileVerdict(nameRaw, built); err != nil {
		t.Fatalf("substring of sent display_name should be accepted: %v", err)
	}

	// A quote from the clipped-away tail of display_name must be rejected.
	tailName := strings.Repeat("名", 200)
	tailRaw := `{"verdict":"AD","reason":"x","evidence":[{"source":"display_name","quote":"` + tailName + `"}]}`
	if _, err := ParseProfileVerdict(tailRaw, built); err == nil {
		t.Fatalf("quote from clipped-away display_name tail accepted, want error")
	}

	// A quote from the clipped-away tail of bio must be rejected. The sent bio
	// is 1024 distinct runes; text beyond the limit differs and cannot be a
	// substring of what was sent.
	tailBio := BioSnapshot{Bio: strings.Repeat("甲", 1024) + strings.Repeat("乙", 100), Status: ProfileStatusReady}
	tailBuilt := BuildProfileInput(nil, baseSender(), tailBio, 100)
	bioTail := strings.Repeat("乙", 10)
	bioRaw := `{"verdict":"AD","reason":"x","evidence":[{"source":"bio","quote":"` + bioTail + `"}]}`
	if _, err := ParseProfileVerdict(bioRaw, tailBuilt); err == nil {
		t.Fatalf("quote from clipped-away bio tail accepted, want error")
	}
}
