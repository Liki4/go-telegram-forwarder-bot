package config

import (
	"strings"
	"testing"
)

func TestVerifyOnlyConfig(t *testing.T) {
	if _, err := loadSpamYAML(t, "anti_spam: {mode: verify_only}"); err == nil || !strings.Contains(err.Error(), "Turnstile") {
		t.Fatalf("missing verification accepted or wrong error: %v", err)
	}
	for _, backend := range []string{
		`turnstile: {public_url: 'https://verify.example.org', site_key: site, secret_key: key}`,
		`verification: {url: 'https://verify.example.org', secret: '` + strings.Repeat("aa", 32) + `'}`,
	} {
		cfg, err := loadSpamYAML(t, `ad_filter: {enabled: true}
llm_ad_filter: {provider: openai, api_key: synthetic, model: test, profile_bait: {mode: block}}
anti_spam:
  mode: verify_only
  `+backend)
		if err != nil {
			t.Fatal(err)
		}
		opts := `{"verification":"off","ai":"on","privacy":"anonymous","profile":"on","restrictions":{"links":true}}`
		p, err := ResolveProtection(cfg, "", opts, true)
		if err != nil || p.Mode != "verify_only" || p.Verification != "required" || p.AI || p.Profile || p.Privacy != "original" || len(p.Restrictions) != 0 {
			t.Fatalf("unexpected policy: %+v %v", p, err)
		}
		p, err = ResolveProtection(cfg, "balanced", opts, true)
		if err != nil || !p.AI || !p.Profile || !p.Restrictions["links"] || p.Privacy != "anonymous" || !cfg.AdFilter.Enabled {
			t.Fatalf("other policy lost overrides: %+v %v", p, err)
		}
	}
}
