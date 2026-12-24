package config

type Config struct {
	ManagerBot    ManagerBotConfig  `mapstructure:"manager_bot"`
	Database      DatabaseConfig    `mapstructure:"database"`
	Redis         RedisConfig       `mapstructure:"redis"`
	RateLimit     RateLimitConfig   `mapstructure:"rate_limit"`
	Retry         RetryConfig       `mapstructure:"retry"`
	Log           LogConfig         `mapstructure:"log"`
	Environment   string            `mapstructure:"environment"`
	EncryptionKey string            `mapstructure:"encryption_key"` // Base64 encoded 32-byte key
	Proxy         ProxyConfig       `mapstructure:"proxy"`
	AdFilter      AdFilterConfig    `mapstructure:"ad_filter"`
	AntiSpam      AntiSpamConfig    `mapstructure:"anti_spam"`
	LLMAdFilter   LLMAdFilterConfig `mapstructure:"llm_ad_filter"`
}

type ManagerBotConfig struct {
	Token      string  `mapstructure:"token"`
	Superusers []int64 `mapstructure:"superusers"`
}

type DatabaseConfig struct {
	Type string `mapstructure:"type"`
	DSN  string `mapstructure:"dsn"`
}

type RedisConfig struct {
	Enabled  bool   `mapstructure:"enabled"`
	Address  string `mapstructure:"address"`
	Password string `mapstructure:"password"`
	DB       int    `mapstructure:"db"`
}

type RateLimitConfig struct {
	TelegramAPI  int `mapstructure:"telegram_api"`
	GuestMessage int `mapstructure:"guest_message"`
}

type RetryConfig struct {
	MaxAttempts     int `mapstructure:"max_attempts"`
	IntervalSeconds int `mapstructure:"interval_seconds"`
}

type LogConfig struct {
	Level    string `mapstructure:"level"`
	Output   string `mapstructure:"output"`
	FilePath string `mapstructure:"file_path"`
}

type ProxyConfig struct {
	Enabled  bool   `mapstructure:"enabled"`
	URL      string `mapstructure:"url"`      // Proxy URL, e.g., "http://127.0.0.1:7890" or "socks5://127.0.0.1:1080"
	Username string `mapstructure:"username"` // Optional: proxy username
	Password string `mapstructure:"password"` // Optional: proxy password
}

type AdFilterConfig struct {
	Enabled bool `mapstructure:"enabled"` // Enable ad filtering (block messages with mentions or URLs)
}

// LLMAdFilterConfig configures the optional LLM-based ad classifier that
// inspects messages which passed the rule-based AdFilter. The feature is
// opt-in per ForwarderBot (Superuser-controlled) and only runs when both
// this block is configured AND the bot has LLMAdFilterEnabled set.
type LLMAdFilterConfig struct {
	Provider           string            `mapstructure:"provider"` // "anthropic" or "openai" (OpenAI-compatible: gpt-*, vLLM, ollama, OpenRouter, ...)
	APIKey             string            `mapstructure:"api_key"`
	BaseURL            string            `mapstructure:"base_url"`             // optional; overrides default endpoint
	Model              string            `mapstructure:"model"`                // e.g., "claude-opus-4-8", "claude-haiku-4-5-20251001", "gpt-4o-mini"
	TimeoutSeconds     int               `mapstructure:"timeout_seconds"`      // request timeout; default 10
	MaxTextChars       int               `mapstructure:"max_text_chars"`       // truncate message text before sending; default 500
	BatchWindowSeconds int               `mapstructure:"batch_window_seconds"` // coalesce Guest messages over this window before judging; default 5
	ProfileBait        ProfileBaitConfig `mapstructure:"profile_bait"`         // separate profile-bait check for greeting-only guest batches; off by default
}

// ProfileBaitConfig configures the separate profile-bait check applied to
// greeting-only guest batches. It is disabled unless Mode is set to
// "observe" or "block", both of which require the global llm_ad_filter
// credentials (Provider/APIKey/Model) to be configured.
type ProfileBaitConfig struct {
	Mode                 string `mapstructure:"mode"`                   // "off", "observe", or "block"; default "off"
	CacheTTLSeconds      int    `mapstructure:"cache_ttl_seconds"`      // TTL for cached profile lookups; default 300
	LookupTimeoutSeconds int    `mapstructure:"lookup_timeout_seconds"` // per-lookup timeout; default 3
}
