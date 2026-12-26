package config

import (
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"
)

func validEnv() map[string]string {
	return map[string]string{
		"PUBLIC_ADDR":             "127.0.0.1:8080",
		"ADMIN_ADDR":              "127.0.0.1:8081",
		"DATA_DIR":                "/var/lib/modelgate",
		"ANTHROPIC_API_KEY_FILE":  "/run/secrets/anthropic",
		"MODELS_CONFIG_FILE":      "/etc/modelgate/models.json",
		"BUDGET_MONTHLY_USD":      "25.50",
		"ADMIN_ALLOWED_USERS":     "alice",
		"ADMIN_PROXY_SECRET_FILE": "/run/secrets/admin-proxy",
	}
}

func getenvFrom(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

func TestLoadMissingRequired(t *testing.T) {
	required := []string{
		"PUBLIC_ADDR",
		"ADMIN_ADDR",
		"DATA_DIR",
		"MODELS_CONFIG_FILE",
		"BUDGET_MONTHLY_USD",
		"ADMIN_ALLOWED_USERS",
		"ADMIN_PROXY_SECRET_FILE",
	}
	for _, name := range required {
		t.Run(name, func(t *testing.T) {
			env := validEnv()
			delete(env, name)
			_, err := Load(getenvFrom(env))
			if err == nil {
				t.Fatalf("Load succeeded without %s", name)
			}
			if !strings.Contains(err.Error(), name) {
				t.Fatalf("error %q does not mention %s", err, name)
			}
		})
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(getenvFrom(validEnv()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		PublicAddr:            "127.0.0.1:8080",
		AdminAddr:             "127.0.0.1:8081",
		MetricsAddr:           "",
		DataDir:               "/var/lib/modelgate",
		AnthropicAPIKeyFile:   "/run/secrets/anthropic",
		AnthropicBaseURL:      "https://api.anthropic.com",
		OpenAIBaseURL:         "https://api.openai.com",
		OpenRouterBaseURL:     "https://openrouter.ai/api",
		ModelsConfigFile:      "/etc/modelgate/models.json",
		BudgetMonthlyUSD:      25.50,
		AdminIdentityHeader:   "Remote-User",
		AdminAllowedUsers:     []string{"alice"},
		AdminProxySecretFile:  "/run/secrets/admin-proxy",
		DefaultMaxTokens:      4096,
		MaxOutputTokens:       128_000,
		MaxBodyBytes:          1 << 20,
		RateLimitPerKeyRPM:    60,
		MaxConcurrentRequests: 8,
		MaxConcurrentBodies:   8,
		MaxBodiesPerKey:       2,
		RequestDeadline:       10 * time.Minute,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("Load = %+v, want %+v", cfg, want)
	}
}

func TestLoadRejectsGarbage(t *testing.T) {
	cases := []struct {
		name  string
		key   string
		value string
	}{
		{"bad float budget", "BUDGET_MONTHLY_USD", "not-a-number"},
		{"zero budget", "BUDGET_MONTHLY_USD", "0"},
		{"negative budget", "BUDGET_MONTHLY_USD", "-5"},
		{"NaN budget", "BUDGET_MONTHLY_USD", "NaN"},
		{"infinite budget", "BUDGET_MONTHLY_USD", "Inf"},
		{"positive infinite budget", "BUDGET_MONTHLY_USD", "+Inf"},
		{"negative infinite budget", "BUDGET_MONTHLY_USD", "-Inf"},
		{"bad max tokens", "DEFAULT_MAX_TOKENS", "many"},
		{"zero max tokens", "DEFAULT_MAX_TOKENS", "0"},
		{"negative max tokens", "DEFAULT_MAX_TOKENS", "-1"},
		{"bad body bytes", "MAX_BODY_BYTES", "1MB"},
		{"zero body bytes", "MAX_BODY_BYTES", "0"},
		{"bad rpm", "RATE_LIMIT_PER_KEY_RPM", "fast"},
		{"zero rpm", "RATE_LIMIT_PER_KEY_RPM", "0"},
		{"bad concurrency", "MAX_CONCURRENT_REQUESTS", "lots"},
		{"zero concurrency", "MAX_CONCURRENT_REQUESTS", "0"},
		{"bad body concurrency", "MAX_CONCURRENT_BODIES", "lots"},
		{"zero body concurrency", "MAX_CONCURRENT_BODIES", "0"},
		{"negative body concurrency", "MAX_CONCURRENT_BODIES", "-2"},
		{"bad per-key bodies", "MAX_BODIES_PER_KEY", "two"},
		{"zero per-key bodies", "MAX_BODIES_PER_KEY", "0"},
		{"per-key bodies above the gateway's", "MAX_BODIES_PER_KEY", "9"},
		{"bad duration", "REQUEST_DEADLINE", "soon"},
		{"zero duration", "REQUEST_DEADLINE", "0s"},
		{"negative duration", "REQUEST_DEADLINE", "-1m"},
		{"blank admin allowlist", "ADMIN_ALLOWED_USERS", " , ,"},
		{"zero output ceiling", "MAX_OUTPUT_TOKENS", "0"},
		{"default above the output ceiling", "MAX_OUTPUT_TOKENS", "1024"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnv()
			env[tc.key] = tc.value
			_, err := Load(getenvFrom(env))
			if err == nil {
				t.Fatalf("Load accepted %s=%q", tc.key, tc.value)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("error %q does not mention %s", err, tc.key)
			}
		})
	}
}

func TestLoadFullEnv(t *testing.T) {
	env := map[string]string{
		"PUBLIC_ADDR":             "0.0.0.0:9000",
		"ADMIN_ADDR":              "127.0.0.1:9001",
		"METRICS_ADDR":            "127.0.0.1:9090",
		"DATA_DIR":                "/data",
		"ANTHROPIC_API_KEY_FILE":  "/secrets/key",
		"OPENAI_API_KEY_FILE":     "/secrets/openai-key",
		"OPENAI_BASE_URL":         "https://openai-proxy.example.com",
		"OPENROUTER_BASE_URL":     "https://openrouter-proxy.example.com",
		"OPENROUTER_API_KEY_FILE": "/secrets/openrouter-key",
		"ANTHROPIC_BASE_URL":      "https://proxy.example.com",
		"MODELS_CONFIG_FILE":      "/conf/models.json",
		"BUDGET_MONTHLY_USD":      "100.25",
		"ADMIN_IDENTITY_HEADER":   "X-Auth-User",
		"ADMIN_ALLOWED_USERS":     " alice, bob@example.com ,",
		"ADMIN_PROXY_SECRET_FILE": "/secrets/admin-proxy",
		"MAX_OUTPUT_TOKENS":       "64000",
		"DEFAULT_MAX_TOKENS":      "2048",
		"MAX_BODY_BYTES":          "5242880",
		"RATE_LIMIT_PER_KEY_RPM":  "120",
		"MAX_CONCURRENT_REQUESTS": "16",
		"MAX_CONCURRENT_BODIES":   "4",
		"MAX_BODIES_PER_KEY":      "3",
		"REQUEST_DEADLINE":        "2m30s",
	}
	cfg, err := Load(getenvFrom(env))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		PublicAddr:            "0.0.0.0:9000",
		AdminAddr:             "127.0.0.1:9001",
		MetricsAddr:           "127.0.0.1:9090",
		DataDir:               "/data",
		AnthropicAPIKeyFile:   "/secrets/key",
		AnthropicBaseURL:      "https://proxy.example.com",
		OpenAIAPIKeyFile:      "/secrets/openai-key",
		OpenAIBaseURL:         "https://openai-proxy.example.com",
		OpenRouterAPIKeyFile:  "/secrets/openrouter-key",
		OpenRouterBaseURL:     "https://openrouter-proxy.example.com",
		ModelsConfigFile:      "/conf/models.json",
		BudgetMonthlyUSD:      100.25,
		AdminIdentityHeader:   "X-Auth-User",
		AdminAllowedUsers:     []string{"alice", "bob@example.com"},
		AdminProxySecretFile:  "/secrets/admin-proxy",
		DefaultMaxTokens:      2048,
		MaxOutputTokens:       64_000,
		MaxBodyBytes:          5242880,
		RateLimitPerKeyRPM:    120,
		MaxConcurrentRequests: 16,
		MaxConcurrentBodies:   4,
		MaxBodiesPerKey:       3,
		RequestDeadline:       2*time.Minute + 30*time.Second,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("Load = %+v, want %+v", cfg, want)
	}
}

func TestLoadProviderBudgets(t *testing.T) {
	cases := []struct {
		name string
		set  map[string]string
		want map[string]float64
	}{
		{"absent means no ceiling", nil, map[string]float64{}},
		{"anthropic only", map[string]string{"BUDGET_MONTHLY_USD_ANTHROPIC": "175"}, map[string]float64{"anthropic": 175}},
		{"both", map[string]string{"BUDGET_MONTHLY_USD_ANTHROPIC": "175", "BUDGET_MONTHLY_USD_OPENAI": "50.5"}, map[string]float64{"anthropic": 175, "openai": 50.5}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnv()
			maps.Copy(env, tc.set)
			cfg, err := Load(getenvFrom(env))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if len(cfg.ProviderBudgetsUSD) != len(tc.want) || !maps.Equal(cfg.ProviderBudgetsUSD, tc.want) {
				t.Fatalf("ProviderBudgetsUSD = %v, want %v", cfg.ProviderBudgetsUSD, tc.want)
			}
		})
	}
}

func TestLoadRejectsInvalidProviderBudgets(t *testing.T) {
	for _, key := range []string{"BUDGET_MONTHLY_USD_ANTHROPIC", "BUDGET_MONTHLY_USD_OPENAI"} {
		for _, value := range []string{"0", "-5", "lots", "NaN", "Inf"} {
			t.Run(key+"="+value, func(t *testing.T) {
				env := validEnv()
				env[key] = value
				_, err := Load(getenvFrom(env))
				want := "config: " + key + ": must be a positive finite number"
				if err == nil || err.Error() != want {
					t.Fatalf("Load with %s=%q: err %v, want %q", key, value, err, want)
				}
			})
		}
	}
}

func TestMaxConcurrentBodiesDefaultsToTheRequestConcurrency(t *testing.T) {
	env := validEnv()
	env["MAX_CONCURRENT_REQUESTS"] = "12"
	cfg, err := Load(getenvFrom(env))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MaxConcurrentBodies != 12 {
		t.Fatalf("MaxConcurrentBodies = %d, want MAX_CONCURRENT_REQUESTS 12", cfg.MaxConcurrentBodies)
	}
}

func TestMaxBodiesPerKeyDefaultsToAQuarterOfTheBodies(t *testing.T) {
	for bodies, want := range map[string]int{"1": 1, "4": 1, "5": 2, "8": 2, "13": 4} {
		t.Run(bodies, func(t *testing.T) {
			env := validEnv()
			env["MAX_CONCURRENT_BODIES"] = bodies
			cfg, err := Load(getenvFrom(env))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.MaxBodiesPerKey != want {
				t.Fatalf("MaxBodiesPerKey with %s bodies = %d, want %d", bodies, cfg.MaxBodiesPerKey, want)
			}
		})
	}
}

func TestLoadWebSearchEnabled(t *testing.T) {
	tests := []struct {
		raw  string
		want bool
	}{{"", false}, {"false", false}, {"true", true}, {"0", false}, {"1", true}}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			env := validEnv()
			if tc.raw != "" {
				env["WEB_SEARCH_ENABLED"] = tc.raw
			}
			cfg, err := Load(getenvFrom(env))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.WebSearchEnabled != tc.want {
				t.Errorf("WebSearchEnabled = %v, want %v", cfg.WebSearchEnabled, tc.want)
			}
		})
	}
}

func TestLoadRejectsInvalidWebSearchEnabled(t *testing.T) {
	for _, raw := range []string{"yes", "on", "enabled", " true"} {
		t.Run(raw, func(t *testing.T) {
			env := validEnv()
			env["WEB_SEARCH_ENABLED"] = raw
			_, err := Load(getenvFrom(env))
			if err == nil || !strings.Contains(err.Error(), "WEB_SEARCH_ENABLED: must be true or false") {
				t.Fatalf("Load(%q) error = %v", raw, err)
			}
		})
	}
}
