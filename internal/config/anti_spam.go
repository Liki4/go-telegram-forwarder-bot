package config

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/viper"
)

type TurnstileConfig struct {
	PublicURL  string `mapstructure:"public_url"`
	SiteKey    string `mapstructure:"site_key"`
	SecretKey  string `mapstructure:"secret_key"`
	ListenAddr string `mapstructure:"listen_addr"`
}

type DecisionConfig struct {
	BaseURL string `mapstructure:"base_url"`
	Model   string `mapstructure:"model"`
	APIKey  string `mapstructure:"api_key"`
	Shadow  bool   `mapstructure:"shadow"`
}

type VerificationConfig struct {
	URL    string `mapstructure:"url"`
	Secret string `mapstructure:"secret" json:"-"`
}

type AntiSpamConfig struct {
	Verification VerificationConfig `mapstructure:"verification"`
	Mode         string             `mapstructure:"mode"` // Empty: original ad_filter / llm_ad_filter pipeline.
	Turnstile    TurnstileConfig    `mapstructure:"turnstile"`
	Decision     DecisionConfig     `mapstructure:"decision"`
	legacyLLM    bool
}

// Resolve exact ${NAME} references only. Never include the value in an error.
func expandCredential(key string, value *string) error {
	v := strings.TrimSpace(*value)
	if strings.HasPrefix(v, "${") {
		if !strings.HasSuffix(v, "}") {
			return fmt.Errorf("invalid environment reference for %s", key)
		}
		v = strings.TrimSpace(os.Getenv(v[2 : len(v)-1]))
		if v == "" {
			return fmt.Errorf("environment variable for %s is unset or empty", key)
		}
	}
	*value = v
	return nil
}

func loadAntiSpam(cfg *Config) error {
	a := &cfg.AntiSpam
	if a.Mode == "" && viper.InConfig("anti_spam") {
		return errors.New("mode is required when anti_spam is configured")
	}
	if viper.InConfig("anti_spam.decision") && !viper.InConfig("anti_spam.decision.shadow") {
		a.Decision.Shadow = true // promotion requires an explicit, calibrated opt-in
	}
	a.legacyLLM = viper.InConfig("llm_ad_filter")
	if viper.InConfig("anti_spam.llm") {
		if a.legacyLLM {
			return errors.New("configure either anti_spam.llm or llm_ad_filter, not both")
		}
		// Reuse the legacy defaults, validation, and transport configuration.
		if err := viper.UnmarshalKey("anti_spam.llm", &cfg.LLMAdFilter); err != nil {
			return errors.New("invalid anti_spam.llm configuration")
		}
		if cfg.LLMAdFilter.Provider == "" {
			return errors.New("anti_spam.llm.provider is required")
		}
	}
	if err := expandCredential("llm api_key", &cfg.LLMAdFilter.APIKey); err != nil {
		return err
	}
	if a.Mode == "" {
		return nil
	}
	if viper.InConfig("anti_spam.verification") {
		if viper.InConfig("anti_spam.turnstile") {
			return errors.New("configure either anti_spam.verification (Worker) or anti_spam.turnstile (built-in), not both")
		}
		if a.Verification.URL == "" || a.Verification.Secret == "" {
			return errors.New("anti_spam.verification requires url and secret")
		}
	}
	for name, value := range map[string]*string{
		"verification.url":     &a.Verification.URL,
		"verification.secret":  &a.Verification.Secret,
		"turnstile.site_key":   &a.Turnstile.SiteKey,
		"turnstile.secret_key": &a.Turnstile.SecretKey,
		"turnstile.public_url": &a.Turnstile.PublicURL,
		"decision.api_key":     &a.Decision.APIKey,
	} {
		if err := expandCredential(name, value); err != nil {
			return err
		}
	}
	return nil
}

func validEndpoint(addr string, origin bool) bool {
	u, err := url.Parse(addr)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(addr, "?#") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return false
		}
	}
	if origin {
		return u.Scheme == "https" && (u.Path == "" || u.EscapedPath() == "/")
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

func validateAntiSpam(cfg *Config) error {
	a := &cfg.AntiSpam
	if a.Mode == "" {
		return nil
	}
	if v := &a.Verification; *v != (VerificationConfig{}) {
		secret, err := hex.DecodeString(v.Secret)
		if !validEndpoint(v.URL, true) || err != nil || len(secret) != 32 {
			return errors.New("anti_spam.verification requires an HTTPS origin and a 64-character hex secret")
		}
		v.URL = strings.TrimSuffix(v.URL, "/")
	}
	t := &a.Turnstile
	if t.PublicURL != "" || t.SecretKey != "" || t.SiteKey != "" {
		if !validEndpoint(t.PublicURL, true) || t.SiteKey == "" || t.SecretKey == "" || t.ListenAddr == "" {
			return errors.New("anti_spam.turnstile requires an HTTPS origin (no path), site_key, secret_key and listen_addr")
		}
		t.PublicURL = strings.TrimSuffix(t.PublicURL, "/")
	}
	if d := a.Decision; d != (DecisionConfig{}) && (!validEndpoint(d.BaseURL, false) || strings.TrimSpace(d.Model) == "") {
		return errors.New("anti_spam.decision requires HTTP(S) base_url and model")
	}
	if c := cfg.LLMAdFilter; c.Provider != "" && (strings.TrimSpace(c.Model) == "" || c.TimeoutSeconds <= 0 || c.BaseURL != "" && !validEndpoint(c.BaseURL, false)) {
		return errors.New("invalid LLM model, base URL or timeout")
	}
	_, err := ResolveProtection(cfg, "", "", false)
	return err
}

func (cfg *Config) HasClassifier() bool {
	llm, d := cfg.LLMAdFilter, cfg.AntiSpam.Decision
	return (llm.Provider != "" && llm.Model != "" && llm.APIKey != "") || (d.Model != "" && d.BaseURL != "")
}

// ProtectionOptions contains explicit per-bot overrides. Empty values inherit
// the preset. These preferences never grant access to an external service.
type ProtectionOptions struct {
	Verification string          `json:"verification,omitempty"`
	Privacy      string          `json:"privacy,omitempty"`
	AI           string          `json:"ai,omitempty"`
	Profile      string          `json:"profile,omitempty"`
	Restrictions map[string]bool `json:"restrictions,omitempty"`
}

var ContentKinds = [...]string{"links", "mentions", "forwards", "contacts", "stickers", "media", "polls"}

func ParseProtectionOptions(raw string) (ProtectionOptions, error) {
	var o ProtectionOptions
	if raw == "" {
		return o, nil
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&o) != nil || d.Decode(new(any)) != io.EOF || !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return o, errors.New("invalid anti-spam options")
	}
	if !slices.Contains([]string{"", "off", "risk", "required"}, o.Verification) ||
		!slices.Contains([]string{"", "original", "protected", "anonymous"}, o.Privacy) ||
		!slices.Contains([]string{"", "on", "off"}, o.AI) ||
		!slices.Contains([]string{"", "on", "off"}, o.Profile) {
		return o, errors.New("invalid anti-spam override")
	}
	for k := range o.Restrictions {
		if !slices.Contains(ContentKinds[:], k) {
			return o, errors.New("unknown content restriction")
		}
	}
	return o, nil
}

// VerifyOnly enforces first-contact verification but no content or source policy.
const VerifyOnly = "verify_only"

type Protection struct {
	Mode, Verification, Privacy string
	AI, Profile                 bool
	Restrictions                map[string]bool
}

// ResolveProtection is shared by the management UI and message ingress.
func ResolveProtection(cfg *Config, modeOverride, options string, aiAuthorized bool) (Protection, error) {
	a := cfg.AntiSpam
	p := Protection{Mode: a.Mode, Verification: "off", Privacy: "original"}
	if modeOverride != "" {
		p.Mode = modeOverride
	}
	o, err := ParseProtectionOptions(options)
	if err != nil {
		return p, err
	}
	hasTurnstile := (a.Verification.URL != "" && a.Verification.Secret != "") ||
		(a.Turnstile.PublicURL != "" && a.Turnstile.SiteKey != "" && a.Turnstile.SecretKey != "")
	switch p.Mode {
	case "", "off":
		return p, nil
	case VerifyOnly:
		if !hasTurnstile {
			return p, errors.New("Verify Only requires Turnstile. Configure a Worker or built-in verification first.")
		}
		// Preserve stored overrides for a later mode change, but do not apply them.
		p.Verification = "required"
		return p, nil
	case "basic":
	case "balanced":
		if hasTurnstile {
			p.Verification = "risk"
		}
	case "strict":
		if o.Verification != "" && o.Verification != "required" {
			return p, errors.New("Strict requires verification. Reset the override or select Balanced.")
		}
		p.Verification = "required"
	default:
		return p, errors.New("anti_spam.mode must be off, basic, balanced, strict or verify_only")
	}
	p.Restrictions = o.Restrictions
	if o.Privacy != "" {
		p.Privacy = o.Privacy
	}
	if p.Mode == "basic" {
		return p, nil
	}
	if o.Verification != "" {
		p.Verification = o.Verification
	}
	if p.Verification != "off" && !hasTurnstile {
		return p, errors.New("Turnstile is not configured. Select Basic or contact the operator.")
	}
	if aiAuthorized && o.AI == "on" && !cfg.HasClassifier() {
		return p, errors.New("AI explicitly enabled but no classifier is configured.")
	}
	p.AI = aiAuthorized && cfg.HasClassifier() && o.AI != "off"
	// Moving a legacy deployment to v2 must not silently enable profile
	// disclosure to the body model. A new provider block opts in to v2.
	allowProfile := !a.legacyLLM || cfg.LLMAdFilter.ProfileBait.Mode == "block"
	if !allowProfile && o.Profile == "on" {
		return p, errors.New("Profile inspection not authorized by the deployment configuration.")
	}
	p.Profile = allowProfile && o.Profile != "off"
	return p, nil
}
