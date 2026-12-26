package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SnowballSH/modelgate/internal/accounting"
	"github.com/SnowballSH/modelgate/internal/config"
	"github.com/SnowballSH/modelgate/internal/models"
	"github.com/SnowballSH/modelgate/internal/provider"
	"github.com/SnowballSH/modelgate/internal/store"
)

const (
	breakerThreshold  = 5
	breakerCooldown   = 30 * time.Second
	drainTimeout      = 30 * time.Second
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 2 * time.Minute
)

// httpServer applies the listener hardening every surface needs. Write
// timeouts stay unset: the public listener streams SSE for up to the
// request deadline.
func httpServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}
}

type Server struct {
	store    *store.Store
	public   *http.Server
	admin    *http.Server
	metrics  *http.Server
	pubLn    net.Listener
	admLn    net.Listener
	metLn    net.Listener
	sentinel *Metrics
}

// New performs every fail-closed startup check, opens the store, and binds
// all listeners. Any missing precondition is an error before a port opens;
// each provider the model table references must have its credential file.
func New(cfg config.Config, static http.Handler) (*Server, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("startup: DATA_DIR: %w", err)
	}
	probe := filepath.Join(cfg.DataDir, ".writable")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		return nil, fmt.Errorf("startup: DATA_DIR %s is not writable: %w", cfg.DataDir, err)
	}
	_ = os.Remove(probe)

	table, err := models.LoadTable(cfg.ModelsConfigFile)
	if err != nil {
		return nil, fmt.Errorf("startup: MODELS_CONFIG_FILE: %w", err)
	}

	providerCredentials := map[string]struct{ envName, path string }{
		models.ProviderAnthropic:  {"ANTHROPIC_API_KEY_FILE", cfg.AnthropicAPIKeyFile},
		models.ProviderOpenAI:     {"OPENAI_API_KEY_FILE", cfg.OpenAIAPIKeyFile},
		models.ProviderOpenRouter: {"OPENROUTER_API_KEY_FILE", cfg.OpenRouterAPIKeyFile},
	}
	apiKeys := map[string]string{}
	var keyFiles []string
	for _, p := range table.Providers() {
		cred := providerCredentials[p]
		if cred.path == "" {
			return nil, fmt.Errorf("startup: the model table uses provider %s but %s is not set", p, cred.envName)
		}
		keyBytes, err := os.ReadFile(cred.path)
		if err != nil {
			return nil, fmt.Errorf("startup: %s: %w", cred.envName, err)
		}
		apiKey := strings.TrimSpace(string(keyBytes))
		if apiKey == "" {
			return nil, fmt.Errorf("startup: %s %s is empty", cred.envName, cred.path)
		}
		apiKeys[p] = apiKey
		keyFiles = append(keyFiles, cred.path)
	}

	if cfg.MaxOutputTokens <= 0 || cfg.DefaultMaxTokens > cfg.MaxOutputTokens {
		return nil, fmt.Errorf("startup: MAX_OUTPUT_TOKENS %d must be positive and at least DEFAULT_MAX_TOKENS %d", cfg.MaxOutputTokens, cfg.DefaultMaxTokens)
	}
	for _, id := range table.IDs() {
		if model, _ := table.Resolve(id); model.DefaultMaxTokens > cfg.MaxOutputTokens {
			return nil, fmt.Errorf("startup: MODELS_CONFIG_FILE: model %q: default_max_tokens %d exceeds MAX_OUTPUT_TOKENS %d", id, model.DefaultMaxTokens, cfg.MaxOutputTokens)
		}
	}
	proxySecret, err := LoadProxySecret(cfg.AdminProxySecretFile)
	if err != nil {
		return nil, fmt.Errorf("startup: ADMIN_PROXY_SECRET_FILE: %w", err)
	}
	boundary, err := NewAdminBoundary(cfg.AdminIdentityHeader, cfg.AdminAllowedUsers, proxySecret)
	if err != nil {
		return nil, fmt.Errorf("startup: %w", err)
	}

	st, err := store.Open(cfg.DataDir, table.ProviderByModel())
	if err != nil {
		return nil, fmt.Errorf("startup: open store: %w", err)
	}

	acct := accounting.New(st, cfg.BudgetMonthlyUSD, cfg.ProviderBudgetsUSD)
	metrics := NewMetrics(cfg.BudgetMonthlyUSD)
	if ks, err := st.ListKeys(context.Background()); err == nil {
		metrics.SetKeyCount(float64(len(ks)))
	}
	metrics.TrackMonthSpend(st, time.Now)
	metrics.TrackProviderSpend(acct, time.Now)
	var up Upstreams
	if key, ok := apiKeys[models.ProviderAnthropic]; ok {
		up.Anthropic = provider.NewClient(cfg.AnthropicBaseURL, key, &http.Client{})
		up.AnthropicBreaker = provider.NewBreaker(breakerThreshold, breakerCooldown, time.Now)
		metrics.TrackBreaker(models.ProviderAnthropic, up.AnthropicBreaker)
	}
	if key, ok := apiKeys[models.ProviderOpenAI]; ok {
		up.OpenAI = provider.NewOpenAIClient(cfg.OpenAIBaseURL, key, &http.Client{})
		up.OpenAIBreaker = provider.NewBreaker(breakerThreshold, breakerCooldown, time.Now)
		metrics.TrackBreaker(models.ProviderOpenAI, up.OpenAIBreaker)
	}
	if key, ok := apiKeys[models.ProviderOpenRouter]; ok {
		up.OpenRouter = provider.NewOpenRouterClient(cfg.OpenRouterBaseURL, key, &http.Client{})
		up.OpenRouterBreaker = provider.NewBreaker(breakerThreshold, breakerCooldown, time.Now)
		metrics.TrackBreaker(models.ProviderOpenRouter, up.OpenRouterBreaker)
	}
	guards := NewGuards(st, acct, table, cfg.RateLimitPerKeyRPM, cfg.MaxConcurrentRequests, time.Now)
	version := cfg.Version
	if version == "" {
		version = "dev"
	}

	s := &Server{store: st, sentinel: metrics}
	s.public = httpServer(NewPublicHandler(
		guards, table, acct, st, up, metrics,
		PublicConfig{
			DefaultMaxTokens:    cfg.DefaultMaxTokens,
			MaxOutputTokens:     cfg.MaxOutputTokens,
			MaxBodyBytes:        cfg.MaxBodyBytes,
			MaxConcurrentBodies: cfg.MaxConcurrentBodies,
			MaxBodiesPerKey:     cfg.MaxBodiesPerKey,
			RequestDeadline:     cfg.RequestDeadline,
			WebSearchEnabled:    cfg.WebSearchEnabled,
			Version:             version,
		}, time.Now))
	s.admin = httpServer(NewAdminHandler(
		st, acct, table, metrics, boundary,
		cfg.BudgetMonthlyUSD, time.Now, rand.Reader, static))

	if s.pubLn, err = net.Listen("tcp", cfg.PublicAddr); err != nil {
		s.closeAll()
		return nil, fmt.Errorf("startup: PUBLIC_ADDR: %w", err)
	}
	if s.admLn, err = net.Listen("tcp", cfg.AdminAddr); err != nil {
		s.closeAll()
		return nil, fmt.Errorf("startup: ADMIN_ADDR: %w", err)
	}
	slog.Info("modelgate starting", "version", version,
		"models", len(table.IDs()), "budget_usd", cfg.BudgetMonthlyUSD, "web_search_enabled", cfg.WebSearchEnabled,
		"public_addr", cfg.PublicAddr, "admin_addr", cfg.AdminAddr, "metrics_addr", cfg.MetricsAddr)
	if cfg.MetricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", metrics.Handler())
		mux.Handle("/ready", NewReadyHandler(st, time.Now, keyFiles...))
		s.metrics = httpServer(mux)
		if s.metLn, err = net.Listen("tcp", cfg.MetricsAddr); err != nil {
			s.closeAll()
			return nil, fmt.Errorf("startup: METRICS_ADDR: %w", err)
		}
	}
	return s, nil
}

func (s *Server) PublicAddr() string { return s.pubLn.Addr().String() }
func (s *Server) AdminAddr() string  { return s.admLn.Addr().String() }
func (s *Server) MetricsAddr() string {
	if s.metLn == nil {
		return ""
	}
	return s.metLn.Addr().String()
}

// Serve blocks until ctx is cancelled or a listener fails, then stops
// accepting and drains in-flight requests for up to drainTimeout.
func (s *Server) Serve(ctx context.Context) error {
	errCh := make(chan error, 3)
	serve := func(srv *http.Server, ln net.Listener) {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}
	go serve(s.public, s.pubLn)
	go serve(s.admin, s.admLn)
	if s.metrics != nil {
		go serve(s.metrics, s.metLn)
	}

	var cause error
	select {
	case <-ctx.Done():
	case cause = <-errCh:
	}

	drainCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	for _, srv := range []*http.Server{s.public, s.admin, s.metrics} {
		if srv != nil {
			_ = srv.Shutdown(drainCtx)
		}
	}
	_ = s.store.Close()
	return cause
}

func (s *Server) closeAll() {
	for _, ln := range []net.Listener{s.pubLn, s.admLn, s.metLn} {
		if ln != nil {
			_ = ln.Close()
		}
	}
	_ = s.store.Close()
}

// Run is the production entry point: New, then Serve until ctx ends.
func Run(ctx context.Context, cfg config.Config, static http.Handler) error {
	s, err := New(cfg, static)
	if err != nil {
		return err
	}
	return s.Serve(ctx)
}
