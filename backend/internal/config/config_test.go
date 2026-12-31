package config

import (
	"strings"
	"testing"
	"time"
)

func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestDefaultsAreValid(t *testing.T) {
	cfg, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxStorageBytes != 1<<30 || cfg.Retention != 7*24*time.Hour || cfg.DebugSampleRate != 0.1 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestInvalidValuesAreAllReported(t *testing.T) {
	bad := map[string]string{
		"LOGWREN_MAX_STORAGE_MB":    "10",
		"LOGWREN_RETENTION_DAYS":    "0",
		"LOGWREN_DEBUG_SAMPLE_RATE": "NaN",
		"LOGWREN_MEMORY_LIMIT_MB":   "512MB",
		"LOGWREN_FLUSH_INTERVAL":    "1",
	}
	_, err := Load(env(bad))
	if err == nil {
		t.Fatal("want an error")
	}
	for key := range bad {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error does not mention %s: %v", key, err)
		}
	}
}

func TestAI(t *testing.T) {
	both := map[string]string{"ANTHROPIC_API_KEY": "a", "OPENAI_API_KEY": "o", "OPENAI_BASE_URL": "http://llm"}
	with := func(kv map[string]string, provider string) map[string]string {
		out := map[string]string{"LOGWREN_AI_PROVIDER": provider}
		for k, v := range kv {
			out[k] = v
		}
		return out
	}
	for name, tc := range map[string]struct {
		env     map[string]string
		want    AI
		wantErr string
	}{
		"off":                {nil, AI{}, ""},
		"anthropic key only": {map[string]string{"ANTHROPIC_API_KEY": "a", "LOGWREN_AI_MODEL": "m"}, AI{"anthropic", "a", "m", ""}, ""},
		"openai key only":    {map[string]string{"OPENAI_API_KEY": "o"}, AI{"openai", "o", "", ""}, ""},
		"both keys":          {both, AI{}, "choose one"},
		"chosen anthropic":   {with(both, "anthropic"), AI{"anthropic", "a", "", ""}, ""},
		"chosen openai":      {with(both, "openai"), AI{"openai", "o", "", "http://llm"}, ""},
		"local model":        {map[string]string{"OPENAI_BASE_URL": "http://llm"}, AI{"openai", "", "", "http://llm"}, ""},
		"missing key":        {with(nil, "openai"), AI{Provider: "openai"}, "OPENAI_API_KEY"},
		"unknown provider":   {with(both, "acme"), AI{}, "LOGWREN_AI_PROVIDER"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(env(tc.env))
			if (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if cfg.AI != tc.want {
				t.Errorf("got %+v, want %+v", cfg.AI, tc.want)
			}
		})
	}
}

func TestSecrets(t *testing.T) {
	cfg, err := Load(env(map[string]string{"LOGWREN_PASSWORD": "twelve chars", "LOGWREN_INGEST_KEY": strings.Repeat("k", 20), "LOGWREN_TRUST_PROXY": "true"}))
	if err != nil || cfg.Credentials.Password != "twelve chars" || len(cfg.Credentials.IngestKey) != 20 || !cfg.TrustProxy {
		t.Errorf("%+v, %v", cfg, err)
	}
	_, err = Load(env(map[string]string{"LOGWREN_PASSWORD": "hunter2", "LOGWREN_INGEST_KEY": strings.Repeat("k", 20) + "\n", "LOGWREN_TRUST_PROXY": "yes"}))
	if err == nil || strings.Count(err.Error(), "want") != 3 {
		t.Fatalf("error = %v, want three problems", err)
	}
	if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "kkkk") {
		t.Errorf("the error repeats a secret: %v", err)
	}
	same := strings.Repeat("s", 20)
	_, err = Load(env(map[string]string{"LOGWREN_PASSWORD": same, "LOGWREN_INGEST_KEY": same}))
	if err == nil || !strings.Contains(err.Error(), "must differ") || strings.Contains(err.Error(), same) {
		t.Errorf("the same password and key: %v", err)
	}
}
