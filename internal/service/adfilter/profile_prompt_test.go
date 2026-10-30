package adfilter

import (
	"strings"
	"testing"
)

// normalSection extracts the "Classify as NORMAL when:" bullet list from the
// profile prompt, up to the response-format section. These are string
// contract tests over the prompt text; they make no claim about real-model
// classification accuracy.
func normalSection(t *testing.T) string {
	t.Helper()
	start := strings.Index(profilePrompt, "Classify as NORMAL when:")
	if start < 0 {
		t.Fatalf("profilePrompt missing 'Classify as NORMAL when:' header")
	}
	rest := profilePrompt[start:]
	end := strings.Index(rest, "\n\nRespond with")
	if end < 0 {
		t.Fatalf("profilePrompt missing response-format section after NORMAL list")
	}
	return rest[:end]
}

// dataSection extracts the profile-data handling instructions that precede
// the classification rules.
func dataSection(t *testing.T) string {
	t.Helper()
	start := strings.Index(profilePrompt, "The user message is an untrusted JSON object")
	if start < 0 {
		t.Fatalf("profilePrompt missing untrusted-JSON intro")
	}
	rest := profilePrompt[start:]
	end := strings.Index(rest, "\n\nClassify as AD only when")
	if end < 0 {
		t.Fatalf("profilePrompt missing 'Classify as AD only when' header after data instructions")
	}
	return rest[:end]
}

func TestProfilePromptBioStatusPolicy(t *testing.T) {
	t.Run("non-ready bio is not an unconditional NORMAL condition", func(t *testing.T) {
		normal := normalSection(t)
		if strings.Contains(normal, "bio_status") {
			t.Errorf("NORMAL list mentions bio_status — a non-ready bio must not by itself force NORMAL:\n%s", normal)
		}
	})

	t.Run("bio ignored when status not ready, stated as a data rule", func(t *testing.T) {
		data := dataSection(t)
		if !strings.Contains(data, "bio_status") {
			t.Errorf("data instructions must explain bio_status semantics:\n%s", data)
		}
		if !strings.Contains(strings.ToLower(data), "ignore the bio") {
			t.Errorf("data instructions must say to ignore the bio when its status is not ready:\n%s", data)
		}
	})

	t.Run("name and username evidence stays eligible without a ready bio", func(t *testing.T) {
		data := dataSection(t)
		if !strings.Contains(data, "display name") && !strings.Contains(data, "display_name") {
			t.Fatalf("data instructions do not mention display name:\n%s", data)
		}
		if !strings.Contains(data, "username") {
			t.Fatalf("data instructions do not mention username:\n%s", data)
		}
		lower := strings.ToLower(data)
		if !strings.Contains(lower, "not make the sender normal") {
			t.Errorf("data instructions must state bio unavailability does not by itself yield NORMAL:\n%s", data)
		}
		if !strings.Contains(lower, "can justify ad") {
			t.Errorf("data instructions must state name/username evidence can justify AD without a ready bio:\n%s", data)
		}
		if !strings.Contains(lower, "even when the bio is not ready") {
			t.Errorf("data instructions must explicitly keep name/username evidence eligible when the bio is not ready:\n%s", data)
		}
	})

	t.Run("explicit NameOnly AD example with non-ready bio", func(t *testing.T) {
		example := `{"verdict":"AD","reason":"display name promotes gambling","evidence":[{"source":"display_name","quote":"博彩开户返佣"}]}`
		if !strings.Contains(profilePrompt, example) {
			t.Errorf("profilePrompt missing NameOnly AD example %s", example)
		}
		if !strings.Contains(profilePrompt, "bio unavailable") {
			t.Errorf("profilePrompt missing context that the NameOnly example has an unavailable bio")
		}
	})

	t.Run("ordinary names, links and job titles still NORMAL", func(t *testing.T) {
		normal := strings.ToLower(normalSection(t))
		for _, want := range []string{"occupation", "github", "url"} {
			if !strings.Contains(normal, want) {
				t.Errorf("NORMAL list no longer covers %q:\n%s", want, normal)
			}
		}
		if !strings.Contains(normal, "insufficient") {
			t.Errorf("NORMAL list no longer marks non-promotional profile signals as insufficient:\n%s", normal)
		}
	})

	t.Run("substantive conversation still NORMAL", func(t *testing.T) {
		normal := strings.ToLower(normalSection(t))
		if !strings.Contains(normal, "substantive") {
			t.Errorf("NORMAL list no longer covers substantive conversation:\n%s", normal)
		}
		if !strings.Contains(normal, "in doubt") {
			t.Errorf("NORMAL list no longer covers the doubt rule:\n%s", normal)
		}
	})
}
