package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
)

// resetViper resets global viper state before/after each test. Tests in this
// file must NOT use t.Parallel because viper uses package-level globals.
func resetViper(t *testing.T) {
	t.Helper()
	viper.Reset()
	t.Cleanup(func() {
		viper.Reset()
	})
}

func TestProfileBaitDefaults(t *testing.T) {
	resetViper(t)
	setDefaults()

	var cfg struct {
		LLMAdFilter LLMAdFilterConfig `mapstructure:"llm_ad_filter"`
	}
	if err := viper.Unmarshal(&cfg); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	if cfg.LLMAdFilter.ProfileBait.Mode != "off" {
		t.Errorf("ProfileBait.Mode = %q, want %q", cfg.LLMAdFilter.ProfileBait.Mode, "off")
	}
	if cfg.LLMAdFilter.ProfileBait.CacheTTLSeconds != 300 {
		t.Errorf("ProfileBait.CacheTTLSeconds = %d, want 300", cfg.LLMAdFilter.ProfileBait.CacheTTLSeconds)
	}
	if cfg.LLMAdFilter.ProfileBait.LookupTimeoutSeconds != 3 {
		t.Errorf("ProfileBait.LookupTimeoutSeconds = %d, want 3", cfg.LLMAdFilter.ProfileBait.LookupTimeoutSeconds)
	}
}

func TestValidateProfileBait(t *testing.T) {
	tests := []struct {
		name    string
		cfg     LLMAdFilterConfig
		wantErr bool
	}{
		{
			name:    "off with nothing configured passes",
			cfg:     LLMAdFilterConfig{ProfileBait: ProfileBaitConfig{Mode: "off", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}},
			wantErr: false,
		},
		{
			name:    "observe without credentials fails",
			cfg:     LLMAdFilterConfig{ProfileBait: ProfileBaitConfig{Mode: "observe", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}},
			wantErr: true,
		},
		{
			// provider missing while api_key and model are set
			name:    "block without provider fails",
			cfg:     LLMAdFilterConfig{APIKey: "sk-test", Model: "gpt-4o-mini", ProfileBait: ProfileBaitConfig{Mode: "block", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}},
			wantErr: true,
		},
		{
			name: "observe fully configured passes",
			cfg: LLMAdFilterConfig{
				Provider: "openai", APIKey: "sk-test", Model: "gpt-4o-mini",
				ProfileBait: ProfileBaitConfig{Mode: "observe", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3},
			},
			wantErr: false,
		},
		{
			name: "block fully configured passes",
			cfg: LLMAdFilterConfig{
				Provider: "anthropic", APIKey: "sk-ant-test", Model: "claude-haiku-4-5-20251001",
				ProfileBait: ProfileBaitConfig{Mode: "block", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3},
			},
			wantErr: false,
		},
		{
			name:    "observe missing provider only fails",
			cfg:     LLMAdFilterConfig{APIKey: "sk-test", Model: "gpt-4o-mini", ProfileBait: ProfileBaitConfig{Mode: "observe", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}},
			wantErr: true,
		},
		{
			name:    "observe missing api_key only fails",
			cfg:     LLMAdFilterConfig{Provider: "openai", Model: "gpt-4o-mini", ProfileBait: ProfileBaitConfig{Mode: "observe", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}},
			wantErr: true,
		},
		{
			name:    "observe missing model only fails",
			cfg:     LLMAdFilterConfig{Provider: "openai", APIKey: "sk-test", ProfileBait: ProfileBaitConfig{Mode: "observe", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}},
			wantErr: true,
		},
		{
			name:    "unknown mode fails",
			cfg:     LLMAdFilterConfig{Provider: "openai", APIKey: "sk-test", Model: "gpt-4o-mini", ProfileBait: ProfileBaitConfig{Mode: "sometimes", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}},
			wantErr: true,
		},
		{
			name:    "empty mode fails",
			cfg:     LLMAdFilterConfig{ProfileBait: ProfileBaitConfig{Mode: "", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}},
			wantErr: true,
		},
		{
			name:    "zero cache ttl fails",
			cfg:     LLMAdFilterConfig{ProfileBait: ProfileBaitConfig{Mode: "off", CacheTTLSeconds: 0, LookupTimeoutSeconds: 3}},
			wantErr: true,
		},
		{
			name:    "negative cache ttl fails",
			cfg:     LLMAdFilterConfig{ProfileBait: ProfileBaitConfig{Mode: "off", CacheTTLSeconds: -1, LookupTimeoutSeconds: 3}},
			wantErr: true,
		},
		{
			name:    "zero lookup timeout fails",
			cfg:     LLMAdFilterConfig{ProfileBait: ProfileBaitConfig{Mode: "off", CacheTTLSeconds: 300, LookupTimeoutSeconds: 0}},
			wantErr: true,
		},
		{
			name:    "negative lookup timeout fails",
			cfg:     LLMAdFilterConfig{ProfileBait: ProfileBaitConfig{Mode: "off", CacheTTLSeconds: 300, LookupTimeoutSeconds: -5}},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateProfileBait(tt.cfg)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateProfileBait() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// validBaseConfig returns a Config that passes all existing validation rules,
// used to verify validateProfileBait is wired into validate.
func validBaseConfig() *Config {
	return &Config{
		ManagerBot: ManagerBotConfig{Token: "test-token", Superusers: []int64{1}},
		Database:   DatabaseConfig{Type: "sqlite", DSN: "test.db"},
		RateLimit:  RateLimitConfig{TelegramAPI: 25, GuestMessage: 1},
		Retry:      RetryConfig{MaxAttempts: 10, IntervalSeconds: 30},
		Log:        LogConfig{Level: "debug", Output: "stdout", FilePath: "bot.log"},
	}
}

func TestValidateRejectsProfileBaitObservWithoutLLMCredentials(t *testing.T) {
	cfg := validBaseConfig()
	cfg.LLMAdFilter.ProfileBait = ProfileBaitConfig{Mode: "observe", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}

	if err := validate(cfg); err == nil {
		t.Error("validate() should fail when profile_bait mode is observe without llm_ad_filter credentials")
	}
}

func TestValidateAcceptsProfileBaitOff(t *testing.T) {
	cfg := validBaseConfig()
	cfg.LLMAdFilter.ProfileBait = ProfileBaitConfig{Mode: "off", CacheTTLSeconds: 300, LookupTimeoutSeconds: 3}

	if err := validate(cfg); err != nil {
		t.Errorf("validate() should pass with profile_bait off: %v", err)
	}
}

func TestLoadFromFileValidatesProfileBait(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	yaml := `
manager_bot:
  token: "test-token"
  superusers: [123456]
database:
  type: "sqlite"
  dsn: "test.db"
log:
  level: "debug"
  output: "stdout"
  file_path: "bot.log"
llm_ad_filter:
  profile_bait:
    mode: "block"
    cache_ttl_seconds: 300
    lookup_timeout_seconds: 3
`
	if err := os.WriteFile(cfgPath, []byte(yaml), 0644); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	if _, err := LoadFromFile(cfgPath); err == nil {
		t.Error("LoadFromFile() should fail: profile_bait mode block without llm_ad_filter credentials")
	}
}
