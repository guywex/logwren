// Package config loads server settings from environment variables. Every
// setting has a working default, and invalid values stop startup.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"logwren/internal/auth"
)

// MinStorageMB is the smallest storage cap covered by the store's tests.
const MinStorageMB = 64

const maxRetentionDays = 3650

type Config struct {
	Addr            string
	ProxyAddr       string // for a reverse proxy only, empty for none
	DataDir         string
	MaxStorageBytes int64
	Retention       time.Duration
	DebugSampleRate float64
	MemoryLimitMB   int
	FlushInterval   time.Duration
	AI              AI
	Credentials     auth.Credentials // empty fields are created by the server
	TrustProxy      bool
}

const (
	ProviderAnthropic = "anthropic"
	ProviderOpenAI    = "openai"
)

// AI configures the assistant. It is off if Provider is empty.
type AI struct {
	Provider string
	APIKey   string
	Model    string // empty for the provider's default
	BaseURL  string // OpenAI-compatible server, empty for OpenAI itself
}

// Load reads settings with getenv, normally os.Getenv.
func Load(getenv func(string) string) (Config, error) {
	l := loader{getenv: getenv}
	cfg := Config{
		// Without HTTPS, only this computer should connect.
		Addr:            l.str("LOGWREN_ADDR", "127.0.0.1:8080"),
		ProxyAddr:       l.str("LOGWREN_PROXY_ADDR", ""),
		DataDir:         l.str("LOGWREN_DATA_DIR", "./data"),
		MaxStorageBytes: int64(l.integer("LOGWREN_MAX_STORAGE_MB", 1024, MinStorageMB, math.MaxInt32)) << 20,
		Retention:       time.Duration(l.integer("LOGWREN_RETENTION_DAYS", 7, 1, maxRetentionDays)) * 24 * time.Hour,
		DebugSampleRate: l.fraction("LOGWREN_DEBUG_SAMPLE_RATE", 0.1),
		MemoryLimitMB:   l.integer("LOGWREN_MEMORY_LIMIT_MB", 512, 128, math.MaxInt32),
		FlushInterval:   l.duration("LOGWREN_FLUSH_INTERVAL", time.Second, 50*time.Millisecond, time.Minute),
		AI:              l.ai(),
		Credentials: auth.Credentials{
			Password:  l.secret("LOGWREN_PASSWORD", 12),
			IngestKey: l.secret("LOGWREN_INGEST_KEY", 20),
		},
		TrustProxy: l.boolean("LOGWREN_TRUST_PROXY"),
	}
	if c := cfg.Credentials; c.Password != "" && c.Password == c.IngestKey {
		l.errs = append(l.errs, errors.New("LOGWREN_PASSWORD and LOGWREN_INGEST_KEY must differ, or every application could read all data"))
	}
	return cfg, errors.Join(l.errs...)
}

// FromEnv loads settings from the process environment.
func FromEnv() (Config, error) { return Load(os.Getenv) }

type loader struct {
	getenv func(string) string
	errs   []error
}

func (l *loader) fail(key, value, want string) {
	l.errs = append(l.errs, fmt.Errorf("%s=%q: want %s", key, value, want))
}

func (l *loader) str(key, def string) string {
	if v := l.getenv(key); v != "" {
		return v
	}
	return def
}

// secret never repeats the value in an error, because errors end up in logs.
func (l *loader) secret(key string, minLength int) string {
	v := l.getenv(key)
	if v != "" && (len(v) < minLength || strings.TrimSpace(v) != v) {
		l.errs = append(l.errs, fmt.Errorf("%s: want at least %d characters, without spaces around them", key, minLength))
	}
	return v
}

func (l *loader) boolean(key string) bool {
	switch v := l.getenv(key); v {
	case "", "false":
		return false
	case "true":
		return true
	default:
		l.fail(key, v, "true or false")
		return false
	}
}

func (l *loader) ai() AI {
	keys := map[string]string{
		ProviderAnthropic: l.getenv("ANTHROPIC_API_KEY"),
		ProviderOpenAI:    l.getenv("OPENAI_API_KEY"),
	}
	const providerKey = "LOGWREN_AI_PROVIDER"
	ai := AI{
		Provider: l.getenv(providerKey),
		Model:    l.getenv("LOGWREN_AI_MODEL"),
	}
	switch ai.Provider {
	case ProviderAnthropic, ProviderOpenAI:
	case "":
		switch {
		case keys[ProviderAnthropic] != "" && keys[ProviderOpenAI] != "":
			l.errs = append(l.errs, fmt.Errorf("both ANTHROPIC_API_KEY and OPENAI_API_KEY are set: choose one with %s", providerKey))
			return AI{}
		case keys[ProviderAnthropic] != "":
			ai.Provider = ProviderAnthropic
		case keys[ProviderOpenAI] != "" || l.getenv("OPENAI_BASE_URL") != "":
			ai.Provider = ProviderOpenAI
		default:
			return AI{}
		}
	default:
		l.fail(providerKey, ai.Provider, ProviderAnthropic+" or "+ProviderOpenAI)
		return AI{}
	}
	ai.APIKey = keys[ai.Provider]
	if ai.Provider == ProviderOpenAI {
		ai.BaseURL = l.getenv("OPENAI_BASE_URL")
	}
	if ai.APIKey == "" && ai.BaseURL == "" {
		l.errs = append(l.errs, fmt.Errorf("%s=%s needs %s_API_KEY", providerKey, ai.Provider, strings.ToUpper(ai.Provider)))
	}
	return ai
}

func (l *loader) integer(key string, def, lo, hi int) int {
	v := l.getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		l.fail(key, v, fmt.Sprintf("an integer from %d to %d", lo, hi))
	}
	return n
}

func (l *loader) fraction(key string, def float64) float64 {
	v := l.getenv(key)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f >= 0 && f <= 1) { // the negation also refuses NaN
		l.fail(key, v, "a number from 0 to 1")
	}
	return f
}

func (l *loader) duration(key string, def, lo, hi time.Duration) time.Duration {
	v := l.getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < lo || d > hi {
		l.fail(key, v, fmt.Sprintf("a duration from %s to %s", lo, hi))
	}
	return d
}
