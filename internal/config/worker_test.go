package config

import (
	"strings"
	"testing"
)

func TestWorkerVerificationConfig(t *testing.T) {
	secret := strings.Repeat("af", 32)
	t.Setenv("TEST_SHARED_VERIFICATION", secret)
	const remote = `verification: {url: 'https://verify.example.org/', secret: '${TEST_SHARED_VERIFICATION}'}`
	for _, mode := range []string{"balanced", "strict"} {
		c, err := loadSpamYAML(t, "anti_spam:\n  mode: "+mode+"\n  "+remote)
		if err != nil {
			t.Fatal(err)
		}
		p, err := ResolveProtection(c, "", "", false)
		if err != nil || p.Verification != map[string]string{"balanced": "risk", "strict": "required"}[mode] || c.AntiSpam.Verification.URL != "https://verify.example.org" || c.AntiSpam.Verification.Secret != secret || c.AntiSpam.Turnstile.PublicURL != "" {
			t.Fatalf("bad worker policy: %v %v", p, err)
		}
	}
	for _, bad := range []string{remote + "\n  turnstile: {public_url: 'https://other.example.org', site_key: a, secret_key: b}", "verification: {}", "verification: {url: 'https://example.org'}", "verification: {secret: '${TEST_SHARED_VERIFICATION}'}", strings.Replace(remote, "https:", "http:", 1), strings.Replace(remote, "org/", "org/test", 1), strings.Replace(remote, "${TEST_SHARED_VERIFICATION}", "not-a-secret", 1), strings.Replace(remote, "${TEST_SHARED_VERIFICATION}", strings.Repeat("g", 64), 1)} {
		if _, err := loadSpamYAML(t, "anti_spam:\n  mode: balanced\n  "+bad); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("accepted malformed or conflicting worker settings or exposed secret")
		}
	}
}
