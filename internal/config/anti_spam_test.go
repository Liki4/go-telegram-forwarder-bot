package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadSpamYAML(t *testing.T, body string) (*Config, error) {
	t.Helper()
	resetViper(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("manager_bot: {token: test, superusers: [1]}\n"+body), 0600); err != nil {
		t.Fatal(err)
	}
	return LoadFromFile(path)
}

func TestAntiSpamRejectsUnavailableCapabilities(t *testing.T) {
	for _, tc := range []string{
		"anti_spam: {mode: strict}",
		"anti_spam: {mode: typo}",
		"anti_spam: {mode: basic, turnstile: {public_url: 'https://example.com'}}",
		"anti_spam: {mode: balanced, decision: {base_url: 'http://decision:8000'}}",
		"anti_spam: {mode: balanced, llm: {provider: openai, api_key: '${TEST_SPAM_UNUSED}', model: m}}",
		"anti_spam: {mode: basic, llm: {provider: openai, api_key: hidden-secret, model: m}}\nllm_ad_filter: {provider: openai, api_key: key, model: m}",
		"anti_spam: {llm: {provider: openai, api_key: hidden-secret, model: m}}",
	} {
		_, err := loadSpamYAML(t, tc)
		if err == nil || strings.Contains(err.Error(), "hidden-secret") {
			t.Errorf("invalid configuration was accepted or leaked a credential: %v", err)
		}
	}
	for _, addr := range []string{"http://example.com", "https://example.com/verify", "https://user@example.com", "https://example.com?t=1", "https://example.com#frag", "https://:8000", "https://example.com:invalid"} {
		_, err := loadSpamYAML(t, "anti_spam: {mode: strict, turnstile: {public_url: '"+addr+"', site_key: key, secret_key: hidden-secret}}")
		if err == nil || strings.Contains(err.Error(), "hidden-secret") {
			t.Errorf("public URL %q: %v", addr, err)
		}
	}
}

func TestAntiSpamConfigAndPolicy(t *testing.T) {
	t.Setenv("TEST_CF_SECRET", "cloud-secret")
	t.Setenv("TEST_LLM_SECRET", "model-secret")
	cfg, err := loadSpamYAML(t, `anti_spam:
  mode: strict
  turnstile:
    public_url: https://verify.example.com/
    site_key: public
    secret_key: ${TEST_CF_SECRET}
  llm:
    provider: openai
    model: x
    api_key: ${TEST_LLM_SECRET}
  decision:
    base_url: http://decision:8000
    model: y
    shadow: true
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AntiSpam.Turnstile.PublicURL != "https://verify.example.com" || cfg.AntiSpam.Turnstile.SecretKey != "cloud-secret" || cfg.AntiSpam.Turnstile.ListenAddr != ":8080" || cfg.LLMAdFilter.APIKey != "model-secret" || cfg.LLMAdFilter.TimeoutSeconds != 10 || !cfg.AntiSpam.Decision.Shadow {
		t.Fatal("custom credentials, URL, or defaults not applied")
	}
	for _, tc := range []struct {
		mode, opts, verification, privacy string
		authorized, ai, profile           bool
	}{
		{"", "", "required", "original", true, true, true},
		{"", `{"ai":"on"}`, "required", "original", false, false, true},
		{"strict", `{"privacy":"protected"}`, "required", "protected", true, true, true},
		{"strict", `{"privacy":"anonymous"}`, "required", "anonymous", true, true, true},
		{"basic", "", "off", "original", true, false, false},
		{"off", "", "off", "original", true, false, false},
		{"balanced", "", "risk", "original", true, true, true},
		{"balanced", `{"verification":"off","ai":"off","privacy":"anonymous","profile":"off"}`, "off", "anonymous", true, false, false},
	} {
		p, err := ResolveProtection(cfg, tc.mode, tc.opts, tc.authorized)
		if err != nil || p.AI != tc.ai || p.Profile != tc.profile || p.Verification != tc.verification || p.Privacy != tc.privacy {
			t.Errorf("%+v: got %+v, %v", tc, p, err)
		}
	}
	for _, bad := range []string{`{"verification":"off"}`, `{"privacy":"invalid"}`, `{"unk":true}`, `{"restrictions":{"contact":true}}`, `{"ai":"false"}`, `{broken`} {
		if _, err := ResolveProtection(cfg, "strict", bad, true); err == nil {
			t.Errorf("accepted invalid override %s", bad)
		}
	}
}

func TestAntiSpamExplicitOffAndBasic(t *testing.T) {
	for _, mode := range []string{"off", "basic"} {
		cfg, err := loadSpamYAML(t, "anti_spam: {mode: "+mode+"}")
		if err != nil || cfg.AntiSpam.Mode != mode {
			t.Fatalf("%s: %v", mode, err)
		}
		p, err := ResolveProtection(cfg, "", `{"ai":"on","profile":"on"}`, true)
		if err != nil || p.AI || p.Profile || p.Verification != "off" {
			t.Fatalf("%s unexpectedly used a service: %+v %v", mode, p, err)
		}
	}
}

func TestAntiSpamRejectsInvalidOriginPort(t *testing.T) {
	for _, port := range []string{"0", "65536"} {
		_, err := loadSpamYAML(t, "anti_spam: {mode: strict, turnstile: {public_url: 'https://example.com:"+port+"', site_key: key, secret_key: secret}}")
		if err == nil {
			t.Errorf("accepted port %s", port)
		}
	}
}

func TestAntiSpamLegacyAndPrivacy(t *testing.T) {
	legacy := "llm_ad_filter: {provider: openai, api_key: k, model: m}\n"
	cfg, err := loadSpamYAML(t, legacy)
	if err != nil || cfg.AntiSpam.Mode != "" {
		t.Fatalf("legacy mode changed: %v", err)
	}
	cfg, err = loadSpamYAML(t, legacy+"anti_spam: {mode: balanced}")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ResolveProtection(cfg, "", "", true)
	if err != nil || !p.AI || p.Profile || p.Verification != "off" {
		t.Fatalf("legacy credentials expanded data scope: %+v %v", p, err)
	}
	if _, err := ResolveProtection(cfg, "strict", "", false); err == nil {
		t.Fatal("strict silently degraded")
	}
	if _, err := ResolveProtection(cfg, "balanced", `{"profile":"on"}`, true); err == nil {
		t.Fatal("manager could enable expanded profile disclosure with legacy credentials")
	}
}

func TestExplicitAIRequiresProvider(t *testing.T) {
	c := &Config{}
	c.AntiSpam.Mode = "balanced"
	if _, err := ResolveProtection(c, "", `{"ai":"on"}`, true); err == nil {
		t.Fatal("explicit AI silently disabled")
	}
}
func TestNewDecisionStartsInShadowUnlessPromoted(t *testing.T) {
	cfg, err := loadSpamYAML(t, "anti_spam: {mode: balanced, decision: {base_url: 'http://localhost:8888', model: test}}")
	if err != nil || !cfg.AntiSpam.Decision.Shadow {
		t.Fatalf("unvalidated decision model given enforcement; err=%v", err)
	}
	cfg, err = loadSpamYAML(t, "anti_spam: {mode: balanced, decision: {base_url: 'http://localhost:8888', model: test, shadow: false}}")
	if err != nil || cfg.AntiSpam.Decision.Shadow {
		t.Fatalf("explicit enforcement lost; err=%v", err)
	}
}
